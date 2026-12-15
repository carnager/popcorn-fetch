package torznab

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"popcorn-fetch/internal/config"
)

func TestTSv2SearchAndDownload(t *testing.T) {
	var gotAPIKey string
	var gotTerm string
	var gotDownloadID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/torrents/video.php":
			gotAPIKey = r.Header.Get("apiKey")
			gotTerm = r.URL.Query().Get("searchTerm")
			_, _ = w.Write([]byte(`{
				"data": [
					{
						"id": 98765,
						"subCat": "movie",
						"name": "Dune.Part.Two.2024.German.DL.1080p.BluRay.x265-GRP",
						"size": 12884901888,
						"seeders": 31,
						"downloads": 210,
						"added": "2024-11-10 12:00:00"
					},
					{
						"id": 98766,
						"subCat": "series",
						"name": "Dune.Prophecy.S01E01.German.DL.1080p.WEB-DL.x265-GRP",
						"size": "3.2 GB",
						"seeders": 18,
						"downloads": 88,
						"added": 1731240000
					}
				]
			}`))
		case "/v2/torrents/download.php":
			gotDownloadID = r.URL.Query().Get("id")
			_, _ = w.Write([]byte("d8:announce4:test4:infod4:name1:ae"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ix, err := NewIndexer(config.IndexerConfig{
		Name:     "ts",
		Type:     "torrentsyndikat-v2",
		URL:      srv.URL + "/v2/torrents",
		APIKey:   "my-secret-v2-key",
		MinDelay: "0s",
	})
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}

	// Movie search filters to subCat=movie only.
	movies, err := ix.Search(context.Background(), Query{Kind: "movie", Title: "Dune Part Two", Year: 2024})
	if err != nil {
		t.Fatalf("movie Search: %v", err)
	}
	if gotAPIKey != "my-secret-v2-key" {
		t.Fatalf("expected apiKey header, got %q", gotAPIKey)
	}
	if gotTerm != "Dune Part Two 2024" {
		t.Fatalf("unexpected searchTerm: %q", gotTerm)
	}
	if len(movies) != 1 || movies[0].GUID != "ts-v2:98765" || movies[0].Seeders != 31 {
		t.Fatalf("unexpected movie results: %+v", movies)
	}

	// TV search filters to subCat=series only and parses human size + S01E01.
	shows, err := ix.Search(context.Background(), Query{Kind: "tv", Title: "Dune Prophecy", Season: 1, Episode: 1})
	if err != nil {
		t.Fatalf("tv Search: %v", err)
	}
	if len(shows) != 1 || shows[0].Season != 1 || shows[0].Episode != 1 || shows[0].SizeBytes < 3<<30 {
		t.Fatalf("unexpected tv results: %+v", shows)
	}

	// Download hits download.php with exact torrent ID.
	payload, err := ix.DownloadTorrent(context.Background(), movies[0].DownloadURL)
	if err != nil || len(payload) == 0 || gotDownloadID != "98765" {
		t.Fatalf("DownloadTorrent failed: id=%q len=%d err=%v", gotDownloadID, len(payload), err)
	}
}

func TestTSv2ProductIDAndTitleFiltering(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"data": [
				{
					"id": 1,
					"subCat": "series",
					"name": "Notes.from.the.Last.Row.S01.German.DL.720p.WEB.x264-WvF",
					"size": 6000000000,
					"seeders": 10,
					"product": {"titleOrigin": "Notes from the Last Row", "year": 2025, "tmdbId": 999999}
				},
				{
					"id": 2,
					"subCat": "series",
					"name": "From.2022.S01.GERMAN.DL.720p.WEB.H264-TSCC",
					"size": 14878563573,
					"seeders": 3,
					"isPack": 1,
					"product": {"titleOrigin": "From", "year": 2022, "tmdbId": 124364, "imdbId": 9813792}
				},
				{
					"id": 3,
					"subCat": "series",
					"name": "From.2022.S01.GERMAN.DL.720p.WEB.H264-OLD",
					"size": 14878563573,
					"seeders": 5,
					"isTrumped": true,
					"product": {"titleOrigin": "From", "year": 2022, "tmdbId": 124364}
				}
			]
		}`))
	}))
	defer srv.Close()

	ix, err := NewIndexer(config.IndexerConfig{
		Name:     "ts",
		Type:     "torrentsyndikat-v2",
		URL:      srv.URL + "/v2/torrents",
		APIKey:   "k",
		MinDelay: "0s",
	})
	if err != nil {
		t.Fatal(err)
	}

	// By title only (no TMDb ID): rejects "Notes from the Last Row" and trumped release.
	got, err := ix.Search(context.Background(), Query{Kind: "tv", Title: "From", Year: 2022, Season: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].GUID != "ts-v2:2" || got[0].TMDbID != 124364 || got[0].IMDbID != "tt9813792" {
		t.Fatalf("unexpected filtered results: %+v", got)
	}

	// By TMDb ID: matches exact product.tmdbId even with localized German title.
	gotByID, err := ix.Search(context.Background(), Query{Kind: "tv", Title: "From", Year: 2022, TMDbID: 124364, Season: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotByID) != 1 || gotByID[0].GUID != "ts-v2:2" {
		t.Fatalf("unexpected TMDb-filtered results: %+v", gotByID)
	}
}

func TestTranslatedSubtitleFallbackRequiresTMDbID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("searchTerm") != "hot wheels lets race 2026" {
			w.Write([]byte(`{"data":[]}`))
			return
		}
		w.Write([]byte(`{"data":[
			{"id":1,"subCat":"movie","name":"Hot.Wheels.Lets.Race.Attacke.des.T.Rex.2026","product":{"tmdbId":1802674}},
			{"id":2,"subCat":"movie","name":"Hot.Wheels.Lets.Race.Other.2026","product":{"tmdbId":42}},
			{"id":3,"subCat":"movie","name":"Hot Wheels Let's Race: Attack of the T-Rex 2026"}
		]}`))
	}))
	defer srv.Close()
	c := NewTSv2Client(config.IndexerConfig{URL: srv.URL, MinDelay: "0s"})
	q := Query{Title: "Hot Wheels Let's Race: Attack of the T-Rex", Kind: "movie", Year: 2026, TMDbID: 1802674}
	got, err := c.Search(context.Background(), q)
	if err != nil || len(got) != 1 || got[0].TMDbID != q.TMDbID {
		t.Fatalf("got %d matches, err %v", len(got), err)
	}
	q.TMDbID = 0
	if got, err := c.Search(context.Background(), q); err != nil || len(got) != 0 {
		t.Fatal("fallback without identity")
	}
}

func TestNumericIMDbWithLeadingZeros(t *testing.T) {
	c := NewTSv2Client(config.IndexerConfig{})
	data := []byte(`{"data":[
 {"id":1,"name":"Das.grosse.Fressen.1973","product":{"tmdbId":10102,"imdbId":70130}},
 {"id":2,"name":"Wrong","product":{"tmdbId":10103,"imdbId":70130}},
 {"id":3,"name":"Conflict","product":{"tmdbId":10102,"imdbId":70131}}
 ]}`)
	page, err := c.parseResponse(data, Query{Kind: "movie", TMDbID: 10102, IMDbID: "tt0070130"})
	if err != nil || len(page.Releases) != 1 || page.Releases[0].IMDbID != "tt0070130" {
		t.Fatalf("expected one canonical match, got %d: %v", len(page.Releases), err)
	}
}
