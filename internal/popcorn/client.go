package popcorn

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"popcorn-fetch/internal/config"
)

// MediaRequest mirrors Popcorn's /api/acquisition/wanted request payload.
type MediaRequest struct {
	ID            int64    `json:"id"`
	UserID        int64    `json:"userId"`
	Username      string   `json:"username,omitempty"`
	Kind          string   `json:"kind"` // "movie" or "tv"
	TMDbID        int      `json:"tmdbId"`
	IMDbID        string   `json:"imdbId,omitempty"`
	TVDbID        int      `json:"tvdbId,omitempty"`
	Title         string   `json:"title"`
	AltTitles     []string `json:"altTitles,omitempty"`
	Year          int      `json:"year,omitempty"`
	ReleaseDate   string   `json:"releaseDate,omitempty"`
	Seasons       []int    `json:"seasons,omitempty"`
	Status        string   `json:"status"`
	Progress      float64  `json:"progress,omitempty"`
	StatusMessage string   `json:"statusMessage,omitempty"`
	ExternalID    string   `json:"externalId,omitempty"`
}

// MonitoredShow mirrors Popcorn's /api/acquisition/wanted monitored show entry.
type MonitoredShow struct {
	TMDbID       int           `json:"tmdbId"`
	IMDbID       string        `json:"imdbId,omitempty"`
	TVDbID       int           `json:"tvdbId,omitempty"`
	Title        string        `json:"title"`
	AltTitles    []string      `json:"altTitles,omitempty"`
	Year         int           `json:"year,omitempty"`
	LibraryID    string        `json:"libraryId,omitempty"`
	Enabled      bool          `json:"enabled"`
	HaveEpisodes map[int][]int `json:"haveEpisodes,omitempty"`
}

// WantedResponse is the JSON returned by GET /api/acquisition/wanted.
type WantedResponse struct {
	RecentReleases bool            `json:"recentReleases"`
	Requests       []MediaRequest  `json:"requests"`
	MonitoredShows []MonitoredShow `json:"monitoredShows"`
	GeneratedAt    string          `json:"generatedAt"`
}

// StatusUpdate is posted to POST /api/acquisition/status.
type StatusUpdate struct {
	RequestID  int64   `json:"requestId,omitempty"`
	Kind       string  `json:"kind,omitempty"`
	TMDbID     int     `json:"tmdbId,omitempty"`
	Status     string  `json:"status"` // approved|searching|downloading|copying|importing|available|failed
	Progress   float64 `json:"progress,omitempty"`
	Message    string  `json:"message,omitempty"`
	ExternalID string  `json:"externalId,omitempty"`
}

// ArrivedNotice is posted to POST /api/acquisition/arrived.
type ArrivedNotice struct {
	DeliveryID string `json:"deliveryId,omitempty"`
	Path       string `json:"path"`
	RequestID  int64  `json:"requestId,omitempty"`
	Kind       string `json:"kind,omitempty"`
	TMDbID     int    `json:"tmdbId,omitempty"`
	LibraryID  string `json:"libraryId,omitempty"`
	AutoImport bool   `json:"autoImport"`
}

// ArrivedResponse is returned by POST /api/acquisition/arrived.
type ArrivedResponse struct {
	OK        bool   `json:"ok"`
	ReleaseID string `json:"releaseId,omitempty"`
	JobID     int64  `json:"jobId,omitempty"`
}

// Client talks to Popcorn's External Acquisition Bridge API.
type Client struct {
	cfg  config.PopcornConfig
	http *http.Client
	v1   atomic.Bool
}

func NewClient(cfg config.PopcornConfig) *Client {
	return &Client{
		cfg:  cfg,
		http: &http.Client{Timeout: 30 * time.Second},
	}
}

// AcquisitionPath follows the API advertised on the normal wanted poll.
// Never replay a mutation against another route after an ambiguous failure.
func (c *Client) AcquisitionPath(action string) string {
	if c.v1.Load() {
		return "/api/v1/acquisition/" + action
	}
	return "/api/acquisition/" + action
}

func (c *Client) newRequest(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.URL+path, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.cfg.APIToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIToken)
	}
	req.Header.Set("User-Agent", "popcorn-fetch/1.0")
	return req, nil
}

// Wanted fetches all approved/active requests and enabled monitored shows.
func (c *Client) Wanted(ctx context.Context) (WantedResponse, error) {
	req, err := c.newRequest(ctx, http.MethodGet, c.AcquisitionPath("wanted"), nil)
	if err != nil {
		return WantedResponse{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return WantedResponse{}, fmt.Errorf("popcorn wanted request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		c.v1.Store(false)
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return WantedResponse{}, fmt.Errorf("popcorn wanted HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out WantedResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&out); err != nil {
		return WantedResponse{}, fmt.Errorf("decode popcorn wanted: %w", err)
	}
	c.v1.Store(resp.Header.Get("Popcornd-API") == "v1")
	return out, nil
}

// ReportStatus pushes live acquisition state/progress back to Popcorn.
func (c *Client) ReportStatus(ctx context.Context, upd StatusUpdate) error {
	req, err := c.newRequest(ctx, http.MethodPost, c.AcquisitionPath("status"), upd)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("popcorn status request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("popcorn status HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// NotifyArrived tells Popcorn that a finished release has been copied into the Inbox.
func (c *Client) NotifyArrived(ctx context.Context, notice ArrivedNotice) (ArrivedResponse, error) {
	req, err := c.newRequest(ctx, http.MethodPost, c.AcquisitionPath("arrived"), notice)
	if err != nil {
		return ArrivedResponse{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return ArrivedResponse{}, fmt.Errorf("popcorn arrived request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return ArrivedResponse{}, fmt.Errorf("popcorn arrived HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var out ArrivedResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil || !out.OK {
		return out, fmt.Errorf("missing arrival acknowledgement")
	}
	return out, nil
}

// RecentTitle intentionally excludes tracker URLs, filenames and credentials.
type RecentTitle struct {
	Kind   string `json:"kind"`
	TMDbID int    `json:"tmdbId"`
	Added  int64  `json:"added"`
}

func (c *Client) PublishRecent(ctx context.Context, titles []RecentTitle) error {
	req, err := c.newRequest(ctx, http.MethodPost, c.AcquisitionPath("recent"), titles)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("recent titles HTTP %d", res.StatusCode)
	}
	return nil
}
