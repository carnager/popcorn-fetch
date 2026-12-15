package engine

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"popcorn-fetch/internal/config"
	"popcorn-fetch/internal/popcorn"
	"popcorn-fetch/internal/qbittorrent"
	"popcorn-fetch/internal/state"
	"popcorn-fetch/internal/transfer"
)

type fakeCopier struct {
	inboxDir string
}

func (f *fakeCopier) Copy(ctx context.Context, remoteContentPath string, onProgress func(transfer.ProgressUpdate)) (string, error) {
	if onProgress != nil {
		onProgress(transfer.ProgressUpdate{Percent: 50, Speed: "40.0MB/s"})
		onProgress(transfer.ProgressUpdate{Percent: 100, Speed: "40.0MB/s"})
	}
	dest := filepath.Join(f.inboxDir, filepath.Base(remoteContentPath))
	if err := os.MkdirAll(f.inboxDir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(dest, []byte("copied"), 0o644); err != nil {
		return "", err
	}
	return dest, nil
}

func TestEndToEndAcquisitionLifecycle(t *testing.T) {
	infoDict := "d6:lengthi1234e4:name8:Dune.mkv12:piece lengthi16384e6:pieces20:01234567890123456789e"
	torrentBytes := []byte("d8:announce18:http://tracker/ann4:info" + infoDict + "e")
	sum := sha1.Sum([]byte(infoDict))
	wantHash := hex.EncodeToString(sum[:])

	// 1. Fake Torznab indexer serving one German DL freeleech BluRay + one CAM.
	var torznabSrv *httptest.Server
	torznabSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dl/1" {
			_, _ = w.Write(torrentBytes)
			return
		}
		xml := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <item>
      <title>Dune.Part.Two.2024.German.DL.1080p.BluRay.x265-GRP</title>
      <guid>g1</guid>
      <size>12000000000</size>
      <enclosure url="%s/dl/1" length="12000000000" type="application/x-bittorrent" />
      <torznab:attr name="seeders" value="25" />
      <torznab:attr name="downloadvolumefactor" value="0" />
    </item>
  </channel>
</rss>`, torznabSrv.URL)
		_, _ = w.Write([]byte(xml))
	}))
	defer torznabSrv.Close()

	// 2. Fake qBittorrent server that transitions from downloading -> complete.
	var qbMu sync.Mutex
	qbComplete := false
	qbAdded := false
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/add":
			qbMu.Lock()
			qbAdded = true
			qbMu.Unlock()
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			qbMu.Lock()
			done := qbComplete
			qbMu.Unlock()
			info := qbittorrent.TorrentInfo{
				Hash:        wantHash,
				Name:        "Dune.Part.Two.2024.mkv",
				Category:    "popcorn",
				State:       "downloading",
				Progress:    0.45,
				DlSpeed:     15 << 20,
				ContentPath: "/downloads/popcorn/Dune.Part.Two.2024.mkv",
			}
			if done {
				info.State = "uploading"
				info.Progress = 1.0
			}
			_ = json.NewEncoder(w).Encode([]qbittorrent.TorrentInfo{info})
		}
	}))
	defer qbSrv.Close()

	// 3. Fake Popcorn Acquisition Bridge server recording statuses and arrived notice.
	var pcMu sync.Mutex
	var statuses []popcorn.StatusUpdate
	var arrived []popcorn.ArrivedNotice
	pcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/acquisition/wanted":
			_ = json.NewEncoder(w).Encode(popcorn.WantedResponse{
				Requests: []popcorn.MediaRequest{{
					ID:     7,
					Kind:   "movie",
					TMDbID: 693134,
					IMDbID: "tt15239678",
					Title:  "Dune: Part Two",
					Year:   2024,
					Status: "approved",
				}},
			})
		case "/api/acquisition/status":
			var upd popcorn.StatusUpdate
			_ = json.NewDecoder(r.Body).Decode(&upd)
			pcMu.Lock()
			statuses = append(statuses, upd)
			pcMu.Unlock()
			w.WriteHeader(http.StatusOK)
		case "/api/acquisition/arrived":
			var notice popcorn.ArrivedNotice
			_ = json.NewDecoder(r.Body).Decode(&notice)
			pcMu.Lock()
			arrived = append(arrived, notice)
			pcMu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"ok":true,"releaseId":"rel-1","jobId":99}`))
		}
	}))
	defer pcSrv.Close()

	inboxDir := t.TempDir()
	cfg := config.Default()
	cfg.Popcorn.URL = pcSrv.URL
	cfg.Popcorn.APIToken = "tok-test"
	cfg.Popcorn.AutoImport = true
	cfg.QBittorrent.URL = qbSrv.URL
	cfg.QBittorrent.Username = "u"
	cfg.QBittorrent.Password = "p"
	cfg.Transfer.InboxDir = inboxDir
	cfg.Indexers = []config.IndexerConfig{{
		Name:      "mock",
		URL:       torznabSrv.URL,
		APIKey:    "k",
		MinDelay:  "0s",
		MovieCats: []int{2000},
		TVCats:    []int{5000},
	}}

	store, err := state.Open(":memory:")
	if err != nil {
		t.Fatalf("state.Open: %v", err)
	}
	defer store.Close()

	eng, err := New(cfg, store, Options{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		Copier:         &fakeCopier{inboxDir: inboxDir},
		SearchCooldown: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	// Verify webhook ping auth & response.
	ts := httptest.NewServer(eng.Handler())
	defer ts.Close()
	pingReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/webhook", bytes.NewReader([]byte(`{"event":"ping"}`)))
	pingReq.Header.Set("Authorization", "Bearer tok-test")
	pingResp, err := http.DefaultClient.Do(pingReq)
	if err != nil || pingResp.StatusCode != http.StatusOK {
		t.Fatalf("webhook ping failed: %v %v", pingResp, err)
	}
	pingResp.Body.Close()

	// Step A: SyncWanted searches Torznab, grabs best release into qBittorrent.
	eng.SyncWanted(context.Background())

	qbMu.Lock()
	wasAdded := qbAdded
	qbMu.Unlock()
	if !wasAdded {
		t.Fatal("expected torrent to be submitted to qBittorrent")
	}

	// Step B: PollDownloads while still downloading -> reports downloading 45%.
	eng.PollDownloads(context.Background())

	// Step C: Mark torrent complete, PollDownloads triggers copy -> arrived callback.
	qbMu.Lock()
	qbComplete = true
	qbMu.Unlock()
	eng.PollDownloads(context.Background())

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		pcMu.Lock()
		n := len(arrived)
		pcMu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	pcMu.Lock()
	defer pcMu.Unlock()
	if len(arrived) != 1 {
		t.Fatalf("expected 1 arrived notice, got %d (statuses=%+v)", len(arrived), statuses)
	}
	if arrived[0].RequestID != 7 || arrived[0].TMDbID != 693134 || !arrived[0].AutoImport {
		t.Fatalf("unexpected arrived notice: %+v", arrived[0])
	}
	if _, err := os.Stat(arrived[0].Path); err != nil {
		t.Fatalf("expected arrived file at %s: %v", arrived[0].Path, err)
	}
}

func TestRecentListingPublishesOnlyQualityMatchedIDs(t *testing.T) {
	var polls, posts int
	now := time.Now().Unix()
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/acquisition/wanted":
			fmt.Fprint(w, `{"recentReleases":true}`)
		case "/v2/torrents/video.php":
			polls++
			if r.Header.Get("apiKey") != "test-key" {
				t.Error("wrong credential")
			}
			switch r.URL.RawQuery {
			case "subCat=series":
				fmt.Fprintf(w, `{"data":[{"id":5,"name":"Show.S01E01.1080p.WEB-DL","size":1000000000,"seeders":8,"added":%d,"subCat":"series","product":{"productType":"series","tmdbId":91}}]}`, now)
			case "subCat=movie":
				fmt.Fprintf(w, `{"nextPageId":71,"data":[
    {"id":1,"name":"Fixture.2025.1080p.WEB-DL","size":5000000000,"seeders":12,"added":%d,"subCat":"movie","product":{"productType":"movie","tmdbId":91}},
    {"id":2,"name":"Fixture.2025.1080p.WEB-DL","size":5000000000,"seeders":12,"added":%d,"subCat":"movie","product":{"productType":"movie","tmdbId":91}}]}`, now, now-300)
			case "pageId=71&subCat=movie":
				fmt.Fprintf(w, `{"nextPageId":60,"data":[{"id":3,"name":"Bad.2025.1080p.WEB-DL","size":5000000000,"seeders":0,"added":%d,"subCat":"movie","product":{"productType":"movie","tmdbId":92}}]}`, now-500)
			case "pageId=60&subCat=movie":
				fmt.Fprintf(w, `{"nextPageId":44,"data":[
    {"id":6,"name":"Older.2025.1080p.WEB-DL","size":5000000000,"seeders":12,"added":%d,"subCat":"movie","product":{"productType":"movie","tmdbId":93}},
    {"id":7,"name":"Expired.2025.1080p.WEB-DL","size":5000000000,"seeders":12,"added":%d,"subCat":"movie","product":{"productType":"movie","tmdbId":94}}]}`, now-6*86400, now-8*86400)
			default:
				t.Errorf("unexpected listing filter %q", r.URL.RawQuery)
			}
		case "/api/acquisition/recent":
			posts++
			var got []popcorn.RecentTitle
			if json.NewDecoder(r.Body).Decode(&got) != nil || len(got) != 1 {
				t.Errorf("unexpected titles %+v", got)
				return
			}
			title := got[0]
			if title.TMDbID == 93 {
				if title.Kind != "movie" || title.Added != now-6*86400 {
					t.Error(title)
				}
			} else if title.TMDbID != 91 || title.Added != now {
				t.Error(title)
			}
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected operation %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer mock.Close()
	cfg := config.Default()
	cfg.Popcorn.URL = mock.URL
	cfg.QBittorrent.URL = mock.URL
	cfg.Quality = config.QualityConfig{MinSeeders: 1}
	cfg.Indexers = []config.IndexerConfig{{Name: "mock", Type: "torrentsyndikat-v2", URL: mock.URL + "/v2/torrents", APIKey: "test-key", MinDelay: "0s"}}
	store, err := state.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for i := range 2 {
		eng, err := New(cfg, store, Options{Logger: slog.Default()})
		if err != nil {
			t.Fatal(err)
		}
		eng.SyncWanted(t.Context())
		select {
		case <-eng.recentTrigger:
		default:
			t.Fatal("missing discovery signal")
		}
		eng.syncRecent(t.Context())
		eng.syncRecent(t.Context())
		// A fresh worker with the same database only needs the newest page per category.
		if polls != 4+i*2 || posts != 3+i*2 {
			t.Fatalf("pass %d polls %d posts %d", i, polls, posts)
		}
	}
}
