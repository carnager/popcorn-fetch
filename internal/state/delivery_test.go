package state

import (
	"context"
	"path/filepath"
	"testing"
)

func TestDeliveryAcrossRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("INSERT INTO grabs(kind,tmdb_id,title,release_title,torrent_hash,status) VALUES('movie',1,'One','One','hash','copying')"); err != nil {
		t.Fatal(err)
	}
	if err = s.QueueDelivery(ctx, 1, "remote", "local", []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if grabs, err := s.ListActiveGrabs(ctx); err != nil || len(grabs) != 0 {
		t.Fatal(grabs, err)
	}
	for _, ok := range []bool{false, true} {
		if _, err = s.db.Exec("UPDATE deliveries SET due=0"); err != nil {
			t.Fatal(err)
		}
		rows, err := s.DueDeliveries(ctx)
		if err != nil || string(rows[1]) != "original" {
			t.Fatal(rows, err)
		}
		if err = s.FinishDelivery(ctx, 1, ok); err != nil {
			t.Fatal(err)
		}
		if rows, err = s.DueDeliveries(ctx); err != nil || len(rows) != 0 {
			t.Fatal(rows, err)
		}
	}
	var n int
	if err = s.db.QueryRow("SELECT count(*) FROM deliveries").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
