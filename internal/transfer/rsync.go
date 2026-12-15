package transfer

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"popcorn-fetch/internal/config"
)

// ProgressUpdate describes live rsync transfer progress.
type ProgressUpdate struct {
	Percent int
	Speed   string
}

// Copier copies finished torrents from the remote seedbox (or local disk when
// ssh_host is empty) into Popcorn's Inbox directory using atomic staging.
// Remote files are NEVER deleted or modified so seeding continues untouched.
type Copier struct {
	cfg      config.TransferConfig
	rsyncBin string
}

func NewCopier(cfg config.TransferConfig) *Copier {
	return &Copier{cfg: cfg, rsyncBin: "rsync"}
}

// MapRemotePath translates a qBittorrent content_path using remote_path_from -> remote_path_to.
func (c *Copier) MapRemotePath(p string) string {
	p = strings.TrimSpace(p)
	from := strings.TrimRight(strings.TrimSpace(c.cfg.RemotePathFrom), "/")
	to := strings.TrimRight(strings.TrimSpace(c.cfg.RemotePathTo), "/")
	if from == "" || p == "" {
		return p
	}
	if p == from {
		return to
	}
	if strings.HasPrefix(p, from+"/") {
		return to + strings.TrimPrefix(p, from)
	}
	return p
}

// Copy transfers remoteContentPath into <inbox_dir>/.popcorn-fetch-tmp/<base>
// and atomically renames it into <inbox_dir>/<base> only after rsync exits 0.
// Returns the final absolute path inside inbox_dir.
func (c *Copier) Copy(ctx context.Context, remoteContentPath string, onProgress func(ProgressUpdate)) (string, error) {
	return c.CopyTo(ctx, remoteContentPath, c.cfg.InboxDir, onProgress)
}

// CopyTo transfers remoteContentPath into <destDir>/.popcorn-fetch-tmp/<base>
// and atomically renames it into <destDir>/<base> only after rsync exits 0.
func (c *Copier) CopyTo(ctx context.Context, remoteContentPath, destDir string, onProgress func(ProgressUpdate)) (string, error) {
	srcPath := c.MapRemotePath(remoteContentPath)
	if strings.TrimSpace(srcPath) == "" {
		return "", fmt.Errorf("empty remote content path")
	}
	srcClean := strings.TrimRight(srcPath, "/")
	base := path.Base(srcClean)
	if base == "" || base == "." || base == "/" {
		return "", fmt.Errorf("cannot determine basename from %q", srcPath)
	}

	// Stage inside a dot-prefixed directory in destDir so:
	// 1. Watchers ignore partial transfers (dot-prefix rule).
	// 2. Final os.Rename into destDir is same-filesystem & atomic.
	stageRoot := filepath.Join(destDir, ".popcorn-fetch-tmp")
	if err := os.MkdirAll(stageRoot, 0o755); err != nil {
		return "", fmt.Errorf("create staging dir: %w", err)
	}
	stageDest := filepath.Join(stageRoot, base)

	args := c.buildRsyncArgs(srcClean, stageRoot)
	cmd := exec.CommandContext(ctx, c.rsyncBin, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start rsync: %w", err)
	}

	readProgress(stdout, onProgress)

	if err := cmd.Wait(); err != nil {
		errText := strings.TrimSpace(stderrBuf.String())
		if errText != "" {
			return "", fmt.Errorf("rsync failed: %w: %s", err, errText)
		}
		return "", fmt.Errorf("rsync failed: %w", err)
	}

	if _, err := os.Stat(stageDest); err != nil {
		return "", fmt.Errorf("expected staged path %s missing after rsync: %w", stageDest, err)
	}

	finalPath := uniqueInboxDest(destDir, base)
	if err := os.Rename(stageDest, finalPath); err != nil {
		return "", fmt.Errorf("atomic move to %s: %w", finalPath, err)
	}
	return finalPath, nil
}

func (c *Copier) buildRsyncArgs(srcClean, stageRoot string) []string {
	// Use -rlt without -p/-o/-g so copying onto NFS/SMB/FUSE mounts never fails
	// with EPERM on chgrp/chown/chmod.
	args := []string{
		"-rlt",
		"--no-perms",
		"--no-owner",
		"--no-group",
		"--omit-dir-times",
		"--partial",
		"--info=progress2",
		"--no-inc-recursive",
	}
	if bw := strings.TrimSpace(c.cfg.BandwidthLimit); bw != "" {
		args = append(args, "--bwlimit="+bw)
	}
	for _, extra := range c.cfg.ExtraArgs {
		if trimmed := strings.TrimSpace(extra); trimmed != "" {
			args = append(args, trimmed)
		}
	}

	host := strings.TrimSpace(c.cfg.SSHHost)
	if host != "" {
		sshCmd := buildSSHCommand(c.cfg)
		args = append(args, "-e", sshCmd)
		target := host
		if u := strings.TrimSpace(c.cfg.SSHUser); u != "" {
			target = u + "@" + host
		}
		// Use --protect-args (-s) so spaces, brackets, and parentheses in release
		// folder/file names survive remote shell parsing untouched.
		args = append(args, "-s", target+":"+srcClean, stageRoot+"/")
	} else {
		// Local copy mode (handy for testing or same-host setups).
		args = append(args, srcClean, stageRoot+"/")
	}
	return args
}

func buildSSHCommand(cfg config.TransferConfig) string {
	parts := []string{"ssh", "-o", "BatchMode=yes", "-o", "ServerAliveInterval=30"}
	if cfg.SSHPort > 0 && cfg.SSHPort != 22 {
		parts = append(parts, "-p", strconv.Itoa(cfg.SSHPort))
	}
	if key := strings.TrimSpace(cfg.SSHKey); key != "" {
		parts = append(parts, "-i", shellQuote(key))
	}
	return strings.Join(parts, " ")
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func uniqueInboxDest(inboxDir, base string) string {
	dest := filepath.Join(inboxDir, base)
	if _, err := os.Stat(dest); os.IsNotExist(err) {
		return dest
	}
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := 2; i < 1000; i++ {
		cand := filepath.Join(inboxDir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			return cand
		}
	}
	return dest
}

var reProgressLine = regexp.MustCompile(`(\d{1,3})%\s+([0-9.]+[A-Za-z]+/s)`)

// ParseProgressLine extracts percent and speed from an rsync --info=progress2 line.
func ParseProgressLine(line string) (ProgressUpdate, bool) {
	m := reProgressLine.FindStringSubmatch(line)
	if len(m) != 3 {
		return ProgressUpdate{}, false
	}
	pct, err := strconv.Atoi(m[1])
	if err != nil {
		return ProgressUpdate{}, false
	}
	if pct > 100 {
		pct = 100
	}
	return ProgressUpdate{Percent: pct, Speed: m[2]}, true
}

func readProgress(r io.Reader, onProgress func(ProgressUpdate)) {
	scanner := bufio.NewScanner(r)
	scanner.Split(splitCRorLF)
	lastPct := -1
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if upd, ok := ParseProgressLine(line); ok {
			if onProgress != nil && upd.Percent != lastPct {
				lastPct = upd.Percent
				onProgress(upd)
			}
		}
	}
}

func splitCRorLF(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i, b := range data {
		if b == '\n' || b == '\r' {
			return i + 1, data[:i], nil
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}
