package popcorn

import (
	"net/http"
	"net/http/httptest"
	"popcorn-fetch/internal/config"
	"testing"
)

func TestVersionNegotiation(t *testing.T) {
	paths := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.Method + " " + r.URL.Path
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing credential")
		}
		if r.URL.Path == "/api/acquisition/wanted" {
			w.Header().Set("Popcornd-API", "v1")
		}
		if r.URL.Path == "/api/v1/acquisition/status" {
			http.Error(w, "failed", 500)
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	client := NewClient(config.PopcornConfig{URL: srv.URL, APIToken: "fixture"})
	ctx := t.Context()
	if _, err := client.Wanted(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.ReportStatus(ctx, StatusUpdate{}); err == nil {
		t.Fatal("expected failure")
	}
	if _, err := client.NotifyArrived(ctx, ArrivedNotice{}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Wanted(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.ReportStatus(ctx, StatusUpdate{}); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"GET /api/acquisition/wanted", "POST /api/v1/acquisition/status", "POST /api/v1/acquisition/arrived", "GET /api/v1/acquisition/wanted", "POST /api/acquisition/status"} {
		select {
		case got := <-paths:
			if got != expected {
				t.Fatalf("got %s, expected %s", got, expected)
			}
		default:
			t.Fatalf("missing %s", expected)
		}
	}
	if len(paths) != 0 {
		t.Fatal("unexpected retry")
	}
}
