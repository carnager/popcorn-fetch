package qbittorrent

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"popcorn-fetch/internal/config"
)

func makeTestTorrent(name string) ([]byte, string) {
	infoDict := "d6:lengthi12345e4:name" + itoa(len(name)) + ":" + name + "12:piece lengthi16384e6:pieces20:01234567890123456789e"
	torrent := []byte("d8:announce18:http://tracker/ann4:info" + infoDict + "e")
	sum := sha1.Sum([]byte(infoDict))
	return torrent, hex.EncodeToString(sum[:])
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestInfoHashFromTorrentAndMagnet(t *testing.T) {
	data, wantHash := makeTestTorrent("Dune.mkv")
	got, err := InfoHashFromTorrent(data)
	if err != nil {
		t.Fatalf("InfoHashFromTorrent: %v", err)
	}
	if got != wantHash {
		t.Fatalf("got hash %s, want %s", got, wantHash)
	}

	mHash, err := InfoHashFromMagnet("magnet:?xt=urn:btih:" + wantHash + "&dn=Dune")
	if err != nil || mHash != wantHash {
		t.Fatalf("InfoHashFromMagnet got (%q, %v), want %q", mHash, err, wantHash)
	}
}

func TestClientLoginAddAndList(t *testing.T) {
	torrentBytes, wantHash := makeTestTorrent("Dune.Part.Two.2024.mkv")
	loggedIn := false
	addedCategory := ""

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			if r.FormValue("username") == "admin" && r.FormValue("password") == "secret" {
				loggedIn = true
				http.SetCookie(w, &http.Cookie{Name: "SID", Value: "ok"})
				_, _ = w.Write([]byte("Ok."))
				return
			}
			w.WriteHeader(http.StatusForbidden)
		case "/api/v2/torrents/add":
			if !loggedIn {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = r.ParseMultipartForm(4 << 20)
			addedCategory = r.FormValue("category")
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			if !loggedIn {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode([]TorrentInfo{{
				Hash:        wantHash,
				Name:        "Dune.Part.Two.2024.mkv",
				Category:    "popcorn",
				State:       "uploading",
				Progress:    1.0,
				ContentPath: "/downloads/popcorn/Dune.Part.Two.2024.mkv",
			}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClient(config.QBittorrentConfig{
		URL:      srv.URL,
		Username: "admin",
		Password: "secret",
		Category: "popcorn",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	hash, err := c.AddTorrentBytes(context.Background(), "dune.torrent", torrentBytes)
	if err != nil {
		t.Fatalf("AddTorrentBytes: %v", err)
	}
	if hash != wantHash {
		t.Fatalf("got hash %s, want %s", hash, wantHash)
	}
	if addedCategory != "popcorn" {
		t.Fatalf("expected category popcorn, got %q", addedCategory)
	}
	list, err := c.ListByCategory(context.Background())
	if err != nil || len(list) != 1 || !list[0].IsComplete() {
		t.Fatalf("ListByCategory unexpected: %+v, %v", list, err)
	}
}

func TestClientAPIKeyAnd204NoContent(t *testing.T) {
	torrentBytes, wantHash := makeTestTorrent("Andor.S02E01.mkv")
	loginCalled := false
	gotAuth := ""

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if gotAuth != "Bearer mock-qbt-key" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/api/v2/auth/login":
			loginCalled = true
			w.WriteHeader(http.StatusNoContent)
		case "/api/v2/app/version":
			_, _ = w.Write([]byte("v5.3.0"))
		case "/api/v2/torrents/add":
			w.WriteHeader(http.StatusNoContent)
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]TorrentInfo{{Hash: wantHash, State: "uploading", Progress: 1.0}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClient(config.QBittorrentConfig{
		URL:      srv.URL,
		APIKey:   "mock-qbt-key",
		Category: "popcorn",
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ver, err := c.Ping(context.Background())
	if err != nil || ver != "v5.3.0" {
		t.Fatalf("Ping got (%q, %v)", ver, err)
	}
	hash, err := c.AddTorrentBytes(context.Background(), "andor.torrent", torrentBytes)
	if err != nil || hash != wantHash {
		t.Fatalf("AddTorrentBytes got (%q, %v), want %q", hash, err, wantHash)
	}
	if loginCalled {
		t.Fatal("expected Bearer API key mode to skip /api/v2/auth/login")
	}
}
