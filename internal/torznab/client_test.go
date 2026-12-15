package torznab

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"popcorn-fetch/internal/config"
)

const sampleTorznabXML = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <title>MockTracker</title>
    <item>
      <title>Dune.Part.Two.2024.German.DL.1080p.BluRay.x265-GRP</title>
      <guid>guid-123</guid>
      <pubDate>Sun, 10 Nov 2024 12:00:00 +0000</pubDate>
      <size>12884901888</size>
      <enclosure url="https://tracker.example/dl/123?passkey=secret" length="12884901888" type="application/x-bittorrent" />
      <torznab:attr name="seeders" value="42" />
      <torznab:attr name="peers" value="50" />
      <torznab:attr name="downloadvolumefactor" value="0" />
      <torznab:attr name="uploadvolumefactor" value="1" />
      <torznab:attr name="imdb" value="15239678" />
      <torznab:attr name="tmdbid" value="693134" />
    </item>
    <item>
      <title>Dune.Part.Two.2024.HDCAM-BAD</title>
      <guid>guid-456</guid>
      <enclosure url="magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567" length="1500000000" type="application/x-bittorrent" />
      <torznab:attr name="seeders" value="5" />
      <torznab:attr name="downloadvolumefactor" value="1" />
    </item>
  </channel>
</rss>`

func TestParseRSS(t *testing.T) {
	rels, err := ParseRSS("mock", []byte(sampleTorznabXML))
	if err != nil {
		t.Fatalf("ParseRSS failed: %v", err)
	}
	if len(rels) != 2 {
		t.Fatalf("expected 2 releases, got %d", len(rels))
	}
	r := rels[0]
	if r.GUID != "guid-123" || r.Seeders != 42 || !r.Freeleech || r.IMDbID != "tt15239678" || r.TMDbID != 693134 {
		t.Fatalf("unexpected release[0]: %+v", r)
	}
	if rels[1].MagnetURL == "" || rels[1].Freeleech {
		t.Fatalf("unexpected release[1]: %+v", rels[1])
	}
}

func TestParseRSSError(t *testing.T) {
	_, err := ParseRSS("mock", []byte(`<error code="100" description="Incorrect user credentials"/>`))
	if err == nil {
		t.Fatal("expected error for torznab <error> document")
	}
}

func TestSearchFallsBackToTitle(t *testing.T) {
	var seenQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenQueries = append(seenQueries, r.URL.RawQuery)
		if r.URL.Query().Get("imdbid") != "" {
			_, _ = w.Write([]byte(`<rss version="2.0"><channel></channel></rss>`))
			return
		}
		_, _ = w.Write([]byte(sampleTorznabXML))
	}))
	defer srv.Close()

	client := NewClient(config.IndexerConfig{
		Name:      "mock",
		URL:       srv.URL,
		APIKey:    "k",
		MinDelay:  "0s",
		MovieCats: []int{2000},
	})
	rels, err := client.Search(context.Background(), Query{
		Kind:   "movie",
		Title:  "Dune Part Two",
		Year:   2024,
		IMDbID: "tt15239678",
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if len(rels) != 2 {
		t.Fatalf("expected 2 fallback results, got %d", len(rels))
	}
	if len(seenQueries) != 2 {
		t.Fatalf("expected 2 requests (ID then title), got %d: %v", len(seenQueries), seenQueries)
	}
}
