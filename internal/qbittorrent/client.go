package qbittorrent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"time"

	"popcorn-fetch/internal/config"
)

// TorrentInfo is the subset of qBittorrent /api/v2/torrents/info we need.
type TorrentInfo struct {
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	Category    string  `json:"category"`
	State       string  `json:"state"`
	Progress    float64 `json:"progress"` // 0.0 .. 1.0
	Size        int64   `json:"size"`
	TotalSize   int64   `json:"total_size"`
	DlSpeed     int64   `json:"dlspeed"`
	ETA         int64   `json:"eta"`
	SavePath    string  `json:"save_path"`
	ContentPath string  `json:"content_path"`
	CompletedOn int64   `json:"completion_on"`
}

// IsComplete reports whether the torrent has finished downloading and its
// files are ready to copy from the seedbox.
func (t TorrentInfo) IsComplete() bool {
	if t.Progress >= 0.9999 {
		switch strings.ToLower(t.State) {
		case "checkingdl", "checkingup", "checkingresumedata", "moving", "allocating":
			return false
		default:
			return true
		}
	}
	switch strings.ToLower(t.State) {
	case "uploading", "stalledup", "queuedup", "forcedup", "pausedup", "stoppedup":
		return true
	default:
		return false
	}
}

// IsError reports whether qBittorrent marked the torrent in an error state.
func (t TorrentInfo) IsError() bool {
	switch strings.ToLower(t.State) {
	case "error", "missingfiles":
		return true
	default:
		return false
	}
}

// Client talks to qBittorrent WebUI API v2 over HTTP(S).
type Client struct {
	cfg      config.QBittorrentConfig
	http     *http.Client
	mu       sync.Mutex
	loggedIn bool
}

func NewClient(cfg config.QBittorrentConfig) (*Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &Client{
		cfg: cfg,
		http: &http.Client{
			Jar:     jar,
			Timeout: 30 * time.Second,
		},
	}, nil
}

func (c *Client) Enabled() bool {
	return strings.TrimSpace(c.cfg.URL) != ""
}

func (c *Client) Login(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loginLocked(ctx)
}

func (c *Client) loginLocked(ctx context.Context) error {
	if !c.Enabled() {
		return fmt.Errorf("qbittorrent.url is not configured")
	}
	if c.cfg.APIKey != "" {
		c.loggedIn = true
		return nil
	}
	form := url.Values{}
	form.Set("username", c.cfg.Username)
	form.Set("password", c.cfg.Password)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL+"/api/v2/auth/login", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", c.cfg.URL)
	req.Header.Set("Origin", c.cfg.URL)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("qbittorrent login request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	// qBittorrent <=5.1 returns 200 "Ok.", qBittorrent 5.2+ returns 204 No Content.
	if resp.StatusCode == http.StatusNoContent {
		c.loggedIn = true
		return nil
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(strings.TrimSpace(string(body)), "Ok") {
		return fmt.Errorf("qbittorrent login failed (HTTP %d)", resp.StatusCode)
	}
	c.loggedIn = true
	return nil
}

func (c *Client) applyHeaders(req *http.Request) {
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	req.Header.Set("Referer", c.cfg.URL)
	req.Header.Set("Origin", c.cfg.URL)
}

func (c *Client) doAuthed(ctx context.Context, buildReq func() (*http.Request, error)) (*http.Response, error) {
	if c.cfg.APIKey != "" {
		req, err := buildReq()
		if err != nil {
			return nil, err
		}
		c.applyHeaders(req)
		return c.http.Do(req)
	}

	c.mu.Lock()
	needLogin := !c.loggedIn && (c.cfg.Username != "" || c.cfg.Password != "")
	if needLogin {
		if err := c.loginLocked(ctx); err != nil {
			c.mu.Unlock()
			return nil, err
		}
	}
	c.mu.Unlock()

	req, err := buildReq()
	if err != nil {
		return nil, err
	}
	c.applyHeaders(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusForbidden {
		return resp, nil
	}
	resp.Body.Close()

	// Session expired — re-login once and retry.
	c.mu.Lock()
	err = c.loginLocked(ctx)
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	req2, err := buildReq()
	if err != nil {
		return nil, err
	}
	c.applyHeaders(req2)
	return c.http.Do(req2)
}

// Ping verifies connectivity and authentication against qBittorrent.
func (c *Client) Ping(ctx context.Context) (string, error) {
	resp, err := c.doAuthed(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.URL+"/api/v2/app/version", nil)
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("qbittorrent version HTTP %d", resp.StatusCode)
	}
	return strings.TrimSpace(string(body)), nil
}

// AddTorrentBytes uploads a .torrent file to qBittorrent and returns its info_hash.
func (c *Client) AddTorrentBytes(ctx context.Context, filename string, torrentData []byte) (string, error) {
	hash, err := InfoHashFromTorrent(torrentData)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(filename) == "" {
		filename = hash + ".torrent"
	}

	build := func() (*http.Request, error) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		fw, err := w.CreateFormFile("torrents", filename)
		if err != nil {
			return nil, err
		}
		if _, err := fw.Write(torrentData); err != nil {
			return nil, err
		}
		if c.cfg.Category != "" {
			_ = w.WriteField("category", c.cfg.Category)
		}
		if c.cfg.SavePath != "" {
			_ = w.WriteField("savepath", c.cfg.SavePath)
		}
		_ = w.Close()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL+"/api/v2/torrents/add", &buf)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", w.FormDataContentType())
		return req, nil
	}

	resp, err := c.doAuthed(ctx, build)
	if err != nil {
		return "", fmt.Errorf("qbittorrent add torrent: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return "", fmt.Errorf("qbittorrent add torrent HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if strings.Contains(strings.ToLower(string(body)), "fails") {
		return "", fmt.Errorf("qbittorrent rejected torrent: %s", strings.TrimSpace(string(body)))
	}
	return hash, nil
}

// AddMagnet submits a magnet URI to qBittorrent and returns its info_hash.
func (c *Client) AddMagnet(ctx context.Context, magnetURL string) (string, error) {
	hash, err := InfoHashFromMagnet(magnetURL)
	if err != nil {
		return "", err
	}
	build := func() (*http.Request, error) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		_ = w.WriteField("urls", magnetURL)
		if c.cfg.Category != "" {
			_ = w.WriteField("category", c.cfg.Category)
		}
		if c.cfg.SavePath != "" {
			_ = w.WriteField("savepath", c.cfg.SavePath)
		}
		_ = w.Close()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL+"/api/v2/torrents/add", &buf)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", w.FormDataContentType())
		return req, nil
	}
	resp, err := c.doAuthed(ctx, build)
	if err != nil {
		return "", fmt.Errorf("qbittorrent add magnet: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return "", fmt.Errorf("qbittorrent add magnet HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return hash, nil
}

// ListByCategory returns all torrents in the configured category (or all if empty).
func (c *Client) ListByCategory(ctx context.Context) ([]TorrentInfo, error) {
	u := c.cfg.URL + "/api/v2/torrents/info"
	if c.cfg.Category != "" {
		u += "?category=" + url.QueryEscape(c.cfg.Category)
	}
	resp, err := c.doAuthed(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("qbittorrent torrents/info HTTP %d", resp.StatusCode)
	}
	var list []TorrentInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&list); err != nil {
		return nil, fmt.Errorf("decode qbittorrent torrents: %w", err)
	}
	for i := range list {
		list[i].Hash = strings.ToLower(list[i].Hash)
	}
	return list, nil
}

// GetTorrent fetches a single torrent by exact info_hash. Returns nil, nil if not found.
func (c *Client) GetTorrent(ctx context.Context, hash string) (*TorrentInfo, error) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if hash == "" {
		return nil, nil
	}
	u := c.cfg.URL + "/api/v2/torrents/info?hashes=" + url.QueryEscape(hash)
	resp, err := c.doAuthed(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("qbittorrent get torrent HTTP %d", resp.StatusCode)
	}
	var list []TorrentInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&list); err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	list[0].Hash = strings.ToLower(list[0].Hash)
	return &list[0], nil
}
