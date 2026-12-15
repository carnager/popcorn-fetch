package transfer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"popcorn-fetch/internal/config"
)

func TestMapRemotePath(t *testing.T) {
	c := NewCopier(config.TransferConfig{
		RemotePathFrom: "/downloads",
		RemotePathTo:   "/home/seed/torrents",
	})
	if got := c.MapRemotePath("/downloads/popcorn/Movie (2024)"); got != "/home/seed/torrents/popcorn/Movie (2024)" {
		t.Fatalf("unexpected mapped path: %q", got)
	}
	if got := c.MapRemotePath("/other/path"); got != "/other/path" {
		t.Fatalf("unmatched path should stay intact, got %q", got)
	}
}

func TestParseProgressLine(t *testing.T) {
	upd, ok := ParseProgressLine("  1,234,567,890  64%   45.21MB/s    0:00:12 (xfr#1, to-chk=0/1)")
	if !ok || upd.Percent != 64 || upd.Speed != "45.21MB/s" {
		t.Fatalf("unexpected progress parse: (%+v, %v)", upd, ok)
	}
}

func TestLocalAtomicCopyLeavesSourceIntact(t *testing.T) {
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("rsync not installed in test environment")
	}
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "seedbox", "Dune.Part.Two.2024.1080p")
	inboxDir := filepath.Join(tmp, "inbox")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(srcDir, "dune.mkv")
	if err := os.WriteFile(srcFile, []byte("fake-mkv-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := NewCopier(config.TransferConfig{InboxDir: inboxDir})
	finalPath, err := c.Copy(context.Background(), srcDir, nil)
	if err != nil {
		t.Fatalf("Copy failed: %v", err)
	}
	wantFinal := filepath.Join(inboxDir, "Dune.Part.Two.2024.1080p")
	if finalPath != wantFinal {
		t.Fatalf("got final path %q, want %q", finalPath, wantFinal)
	}
	gotBytes, err := os.ReadFile(filepath.Join(finalPath, "dune.mkv"))
	if err != nil || string(gotBytes) != "fake-mkv-payload" {
		t.Fatalf("copied file mismatch: %q, %v", string(gotBytes), err)
	}
	// Verify seedbox source was left completely untouched.
	if _, err := os.Stat(srcFile); err != nil {
		t.Fatalf("source file should still exist on seedbox: %v", err)
	}
}
