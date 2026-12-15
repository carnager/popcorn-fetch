package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"popcorn-fetch/internal/config"
)

var videoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".m4v": true, ".mov": true, ".avi": true,
	".webm": true, ".ts": true, ".m2ts": true, ".wmv": true, ".mpg": true, ".mpeg": true,
}

type ProbeStats struct {
	Files          int
	TotalBytes     int64
	TotalDurationS float64
	BitrateKbps    int
	MaxHeight      int
	MaxWidth       int
}

type Decision struct {
	NeedsTranscode bool
	Preset         string
	Reason         string
	Stats          ProbeStats
}

// JobRequest matches transcodr's POST /api/jobs & *.transcodr.json schema.
type JobRequest struct {
	Input         string `json:"input"`
	OutputDir     string `json:"outputDir"`
	Preset        string `json:"preset"`
	Analyze       bool   `json:"analyze"`
	DeleteSource  bool   `json:"deleteSource"`
	ProgressURL   string `json:"progressUrl,omitempty"`
	ArrivedURL    string `json:"arrivedUrl,omitempty"`
	CallbackToken string `json:"callbackToken,omitempty"`
	RequestID     int64  `json:"requestId,omitempty"`
	Kind          string `json:"kind,omitempty"`
	TMDbID        int    `json:"tmdbId,omitempty"`
	LibraryID     string `json:"libraryId,omitempty"`
}

// Evaluate probes the release's video files with ffprobe and decides based on
// real overall bitrate (size / duration) and resolution whether it should go
// through transcodr before entering Popcorn's _incoming.
func Evaluate(ctx context.Context, path, kind string, cfg config.TranscodeConfig) (Decision, error) {
	isTV := strings.EqualFold(kind, "tv") || strings.EqualFold(kind, "show") || strings.EqualFold(kind, "series")
	preset := cfg.MoviePreset
	maxKbps := cfg.MovieMaxKbps
	maxHeight := cfg.MovieMaxHeight
	if isTV {
		preset = cfg.TVPreset
		maxKbps = cfg.TVMaxKbps
		maxHeight = cfg.TVMaxHeight
	}
	if cfg.RouteAll {
		return Decision{
			NeedsTranscode: true,
			Preset:         preset,
			Reason:         "route_all enabled",
		}, nil
	}

	videos, err := collectVideos(path)
	if err != nil {
		return Decision{Preset: preset}, err
	}
	if len(videos) == 0 {
		return Decision{NeedsTranscode: false, Preset: preset, Reason: "no video files found"}, nil
	}

	var stats ProbeStats
	stats.Files = len(videos)
	for _, vp := range videos {
		sz, dur, w, h, perr := probeFile(ctx, cfg.FFprobePath, vp)
		if perr != nil {
			continue
		}
		stats.TotalBytes += sz
		stats.TotalDurationS += dur
		if h > stats.MaxHeight {
			stats.MaxHeight = h
		}
		if w > stats.MaxWidth {
			stats.MaxWidth = w
		}
	}
	if stats.TotalDurationS > 1 {
		stats.BitrateKbps = int(float64(stats.TotalBytes) * 8.0 / stats.TotalDurationS / 1000.0)
	}
	return decideFromStats(stats, preset, maxKbps, maxHeight), nil
}

func decideFromStats(stats ProbeStats, preset string, maxKbps, maxHeight int) Decision {
	d := Decision{Preset: preset, Stats: stats}
	if maxHeight > 0 && stats.MaxHeight > maxHeight+32 {
		d.NeedsTranscode = true
		d.Reason = fmt.Sprintf("%dp exceeds %dp cap (%.1f Mb/s)", stats.MaxHeight, maxHeight, float64(stats.BitrateKbps)/1000.0)
		return d
	}
	if maxKbps > 0 && stats.BitrateKbps > maxKbps {
		d.NeedsTranscode = true
		d.Reason = fmt.Sprintf("%.1f Mb/s exceeds %.1f Mb/s threshold", float64(stats.BitrateKbps)/1000.0, float64(maxKbps)/1000.0)
		return d
	}
	d.Reason = fmt.Sprintf("%.1f Mb/s at %dp (within limit)", float64(stats.BitrateKbps)/1000.0, stats.MaxHeight)
	return d
}

func collectVideos(root string) ([]string, error) {
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		if videoExts[strings.ToLower(filepath.Ext(root))] {
			return []string{root}, nil
		}
		return nil, nil
	}
	var all, big []string
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") || !videoExts[strings.ToLower(filepath.Ext(name))] {
			return nil
		}
		all = append(all, p)
		fi, serr := d.Info()
		if serr == nil && fi.Size() >= 40<<20 && !strings.Contains(strings.ToLower(name), "sample") {
			big = append(big, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(big) > 0 {
		return big, nil
	}
	return all, nil
}

func probeFile(ctx context.Context, ffprobeBin, path string) (sizeBytes int64, durationSec float64, width, height int, err error) {
	if ffprobeBin == "" {
		ffprobeBin = "ffprobe"
	}
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, ffprobeBin,
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		path,
	)
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	var parsed struct {
		Format struct {
			Size     string `json:"size"`
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType string `json:"codec_type"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return 0, 0, 0, 0, err
	}
	sizeBytes, _ = strconv.ParseInt(parsed.Format.Size, 10, 64)
	if sizeBytes == 0 {
		if fi, serr := os.Stat(path); serr == nil {
			sizeBytes = fi.Size()
		}
	}
	durationSec, _ = strconv.ParseFloat(parsed.Format.Duration, 64)
	for _, st := range parsed.Streams {
		if st.CodecType == "video" && st.Height > 0 {
			width, height = st.Width, st.Height
			break
		}
	}
	return sizeBytes, durationSec, width, height, nil
}

// WriteManifest atomically writes <queueDir>/<base>.transcodr.json so
// transcodr --serve's watcher picks it up automatically on boot if offline now.
func WriteManifest(queueDir, stagedPath string, req JobRequest) (string, error) {
	if err := os.MkdirAll(queueDir, 0o755); err != nil {
		return "", err
	}
	base := filepath.Base(strings.TrimRight(stagedPath, "/"))
	manifest := filepath.Join(queueDir, base+".transcodr.json")
	tmp := filepath.Join(queueDir, "."+base+".transcodr.json.tmp")
	data, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, manifest); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return manifest, nil
}

// SubmitJob nudges transcodr's REST API immediately if the desktop is online.
func SubmitJob(ctx context.Context, apiURL, token string, req JobRequest) (string, error) {
	if strings.TrimSpace(apiURL) == "" {
		return "", fmt.Errorf("transcode.api_url not configured")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(rctx, http.MethodPost, strings.TrimRight(apiURL, "/")+"/api/jobs", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("transcodr API %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(respBody, &out)
	return out.ID, nil
}
