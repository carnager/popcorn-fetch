package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	toml "github.com/pelletier/go-toml/v2"
)

type Config struct {
	Server      ServerConfig      `toml:"server"`
	Popcorn     PopcornConfig     `toml:"popcorn"`
	QBittorrent QBittorrentConfig `toml:"qbittorrent"`
	Transfer    TransferConfig    `toml:"transfer"`
	Transcode   TranscodeConfig   `toml:"transcode"`
	Indexers    []IndexerConfig   `toml:"indexers"`
	Quality     QualityConfig     `toml:"quality"`
}

type ServerConfig struct {
	Listen   string `toml:"listen"`
	Database string `toml:"database"`
	LogLevel string `toml:"log_level"`
}

type PopcornConfig struct {
	URL          string `toml:"url"`
	APIToken     string `toml:"api_token"`
	PollInterval string `toml:"poll_interval"`
	AutoImport   bool   `toml:"auto_import"`
}

type QBittorrentConfig struct {
	URL          string `toml:"url"`
	APIKey       string `toml:"api_key"` // qBittorrent 5.2+ Bearer API key (qbt_...)
	Username     string `toml:"username"`
	Password     string `toml:"password"`
	Category     string `toml:"category"`
	SavePath     string `toml:"save_path"`
	PollInterval string `toml:"poll_interval"`
}

type TransferConfig struct {
	SSHHost        string   `toml:"ssh_host"`
	SSHUser        string   `toml:"ssh_user"`
	SSHPort        int      `toml:"ssh_port"`
	SSHKey         string   `toml:"ssh_key"`
	RemotePathFrom string   `toml:"remote_path_from"`
	RemotePathTo   string   `toml:"remote_path_to"`
	InboxDir       string   `toml:"inbox_dir"`
	BandwidthLimit string   `toml:"bandwidth_limit"`
	ExtraArgs      []string `toml:"extra_args"`
}

type TranscodeConfig struct {
	Enabled            bool   `toml:"enabled"`
	APIURL             string `toml:"api_url"` // e.g. "http://caprica:8195"
	APIToken           string `toml:"api_token"`
	QueueDir           string `toml:"queue_dir"`            // e.g. "/mnt/nas/Videos/_transcode"
	PopcornCallbackURL string `toml:"popcorn_callback_url"` // reachable from transcoder host, e.g. "http://server.example.org:8097"
	FFprobePath        string `toml:"ffprobe_path"`         // defaults to "ffprobe"
	// Size/time analysis thresholds (overall bitrate in kbps + resolution cap).
	MovieMaxKbps   int    `toml:"movie_max_kbps"`   // default 5500 (~5 GB / 2h)
	TVMaxKbps      int    `toml:"tv_max_kbps"`      // default 3500 (~1.2 GB / 45m)
	MovieMaxHeight int    `toml:"movie_max_height"` // default 1080
	TVMaxHeight    int    `toml:"tv_max_height"`    // default 720
	MoviePreset    string `toml:"movie_preset"`     // default "movies"
	TVPreset       string `toml:"tv_preset"`        // default "tvshows"
	// RouteAll sends every movie/TV release through transcodr so transcodr's own
	// analysis normalizes audio (Opus stereo 128) & SRT subs even if video is copied.
	RouteAll bool `toml:"route_all"`
}

type IndexerConfig struct {
	Name            string `toml:"name"`
	Type            string `toml:"type"` // "torznab" (default) or "torrentsyndikat-v2"
	URL             string `toml:"url"`
	APIKey          string `toml:"api_key"`
	MinDelay        string `toml:"min_delay"`
	MovieCats       []int  `toml:"movie_cats"`
	TVCats          []int  `toml:"tv_cats"`
	FreeleechOnly   bool   `toml:"freeleech_only"`
	PreferFreeleech bool   `toml:"prefer_freeleech"`
}

type QualityOverride struct {
	AllowedResolutions   []string `toml:"allowed_resolutions"`
	PreferredResolutions []string `toml:"preferred_resolutions"`
	PreferredLanguages   []string `toml:"preferred_languages"`
	RequireLanguages     []string `toml:"require_languages"`
	PreferredSources     []string `toml:"preferred_sources"`
	PreferredCodecs      []string `toml:"preferred_codecs"`
	RejectTerms          []string `toml:"reject_terms"`
	MustContain          []string `toml:"must_contain"`
	MinSeeders           *int     `toml:"min_seeders"`
	MinSizeMB            *int64   `toml:"min_size_mb"`
	MaxSizeMB            *int64   `toml:"max_size_mb"`
}

type QualityConfig struct {
	AllowedResolutions   []string         `toml:"allowed_resolutions"`
	PreferredResolutions []string         `toml:"preferred_resolutions"`
	PreferredLanguages   []string         `toml:"preferred_languages"`
	RequireLanguages     []string         `toml:"require_languages"`
	PreferredSources     []string         `toml:"preferred_sources"`
	PreferredCodecs      []string         `toml:"preferred_codecs"`
	RejectTerms          []string         `toml:"reject_terms"`
	MustContain          []string         `toml:"must_contain"`
	MinSeeders           int              `toml:"min_seeders"`
	MinMovieMB           int64            `toml:"min_movie_mb"`
	MaxMovieMB           int64            `toml:"max_movie_mb"`
	MinEpisodeMB         int64            `toml:"min_episode_mb"`
	MaxEpisodeMB         int64            `toml:"max_episode_mb"`
	PreferFreeleech      bool             `toml:"prefer_freeleech"`
	DryRun               bool             `toml:"dry_run"`
	Movies               *QualityOverride `toml:"movies"`
	TV                   *QualityOverride `toml:"tv"`
}

// ForKind returns a QualityConfig with [quality.movies] or [quality.tv]
// overrides merged onto the base [quality] settings.
func (q QualityConfig) ForKind(kind string) QualityConfig {
	out := q
	var ov *QualityOverride
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "movie", "movies":
		ov = q.Movies
	case "tv", "show", "shows", "series":
		ov = q.TV
	}
	if ov == nil {
		return out
	}
	if len(ov.AllowedResolutions) > 0 {
		out.AllowedResolutions = ov.AllowedResolutions
	}
	if len(ov.PreferredResolutions) > 0 {
		out.PreferredResolutions = ov.PreferredResolutions
	}
	if len(ov.PreferredLanguages) > 0 {
		out.PreferredLanguages = ov.PreferredLanguages
	}
	if len(ov.RequireLanguages) > 0 {
		out.RequireLanguages = ov.RequireLanguages
	}
	if len(ov.PreferredSources) > 0 {
		out.PreferredSources = ov.PreferredSources
	}
	if len(ov.PreferredCodecs) > 0 {
		out.PreferredCodecs = ov.PreferredCodecs
	}
	if len(ov.RejectTerms) > 0 {
		out.RejectTerms = ov.RejectTerms
	}
	if len(ov.MustContain) > 0 {
		out.MustContain = ov.MustContain
	}
	if ov.MinSeeders != nil {
		out.MinSeeders = *ov.MinSeeders
	}
	if ov.MinSizeMB != nil {
		if strings.EqualFold(kind, "movie") {
			out.MinMovieMB = *ov.MinSizeMB
		} else {
			out.MinEpisodeMB = *ov.MinSizeMB
		}
	}
	if ov.MaxSizeMB != nil {
		if strings.EqualFold(kind, "movie") {
			out.MaxMovieMB = *ov.MaxSizeMB
		} else {
			out.MaxEpisodeMB = *ov.MaxSizeMB
		}
	}
	return out
}

func Default() Config {
	return Config{
		Server: ServerConfig{
			Listen:   "127.0.0.1:8190",
			Database: "~/.local/share/popcorn-fetch/state.db",
			LogLevel: "info",
		},
		Popcorn: PopcornConfig{
			URL:          "http://127.0.0.1:8097",
			PollInterval: "5m",
			AutoImport:   true,
		},
		QBittorrent: QBittorrentConfig{
			Category:     "popcorn",
			PollInterval: "30s",
		},
		Transcode: TranscodeConfig{
			FFprobePath:    "ffprobe",
			MovieMaxKbps:   5500,
			TVMaxKbps:      3500,
			MovieMaxHeight: 1080,
			TVMaxHeight:    720,
			MoviePreset:    "movies",
			TVPreset:       "tvshows",
		},
		Quality: QualityConfig{
			AllowedResolutions:   []string{"2160p", "1080p", "720p"},
			PreferredResolutions: []string{"1080p", "2160p", "720p"},
			PreferredLanguages:   []string{"german", "dl"},
			PreferredSources:     []string{"bluray", "web-dl", "remux", "webrip"},
			PreferredCodecs:      []string{"hevc", "h264"},
			RejectTerms:          []string{"cam", "hdcam", "ts", "telesync", "tc", "telecine", "screener", "dvdscr", "korsub", "hc", "hardcoded"},
			MinSeeders:           1,
			MinMovieMB:           500,
			MaxMovieMB:           60000,
			MinEpisodeMB:         80,
			MaxEpisodeMB:         15000,
			PreferFreeleech:      true,
		},
	}
}

func Load(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(expandHome(path))
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c *Config) Normalize() {
	c.Server.Database = expandHome(c.Server.Database)
	c.Transfer.SSHKey = expandHome(c.Transfer.SSHKey)
	c.Transfer.InboxDir = expandHome(c.Transfer.InboxDir)
	c.Transcode.QueueDir = expandHome(c.Transcode.QueueDir)
	c.Transcode.APIURL = strings.TrimRight(strings.TrimSpace(c.Transcode.APIURL), "/")
	c.Transcode.APIToken = strings.TrimSpace(c.Transcode.APIToken)
	c.Transcode.PopcornCallbackURL = strings.TrimRight(strings.TrimSpace(c.Transcode.PopcornCallbackURL), "/")
	if strings.TrimSpace(c.Transcode.FFprobePath) == "" {
		c.Transcode.FFprobePath = "ffprobe"
	}
	if strings.TrimSpace(c.Transcode.MoviePreset) == "" {
		c.Transcode.MoviePreset = "movies"
	}
	if strings.TrimSpace(c.Transcode.TVPreset) == "" {
		c.Transcode.TVPreset = "tvshows"
	}
	if c.Transcode.MovieMaxKbps <= 0 {
		c.Transcode.MovieMaxKbps = 5500
	}
	if c.Transcode.TVMaxKbps <= 0 {
		c.Transcode.TVMaxKbps = 3500
	}
	if c.Transcode.MovieMaxHeight <= 0 {
		c.Transcode.MovieMaxHeight = 1080
	}
	if c.Transcode.TVMaxHeight <= 0 {
		c.Transcode.TVMaxHeight = 720
	}
	c.Popcorn.URL = strings.TrimRight(strings.TrimSpace(c.Popcorn.URL), "/")
	c.Popcorn.APIToken = strings.TrimSpace(c.Popcorn.APIToken)
	c.QBittorrent.URL = strings.TrimRight(strings.TrimSpace(c.QBittorrent.URL), "/")
	c.QBittorrent.APIKey = strings.TrimSpace(c.QBittorrent.APIKey)
	if strings.TrimSpace(c.QBittorrent.Category) == "" {
		c.QBittorrent.Category = "popcorn"
	}
	if strings.TrimSpace(c.Server.Listen) == "" {
		c.Server.Listen = "127.0.0.1:8190"
	}
	for i := range c.Indexers {
		t := strings.ToLower(strings.TrimSpace(c.Indexers[i].Type))
		switch t {
		case "", "torznab":
			t = "torznab"
		case "torrentsyndikat-v2", "torrentsyndikat", "ts-v2", "ts":
			t = "torrentsyndikat-v2"
		}
		c.Indexers[i].Type = t
		c.Indexers[i].URL = strings.TrimRight(strings.TrimSpace(c.Indexers[i].URL), "/")
		c.Indexers[i].APIKey = strings.TrimSpace(c.Indexers[i].APIKey)
		if c.Indexers[i].Name == "" {
			c.Indexers[i].Name = fmt.Sprintf("indexer-%d", i+1)
		}
		if len(c.Indexers[i].MovieCats) == 0 {
			c.Indexers[i].MovieCats = []int{2000}
		}
		if len(c.Indexers[i].TVCats) == 0 {
			c.Indexers[i].TVCats = []int{5000}
		}
		if strings.TrimSpace(c.Indexers[i].MinDelay) == "" {
			c.Indexers[i].MinDelay = "3s"
		}
	}
}

func (c Config) Validate() error {
	if c.Popcorn.URL == "" {
		return fmt.Errorf("popcorn.url is required")
	}
	if c.Popcorn.APIToken == "" {
		return fmt.Errorf("popcorn.api_token is required")
	}
	if c.Transfer.InboxDir == "" {
		return fmt.Errorf("transfer.inbox_dir is required")
	}
	if c.Transcode.Enabled && c.Transcode.QueueDir == "" {
		return fmt.Errorf("transcode.queue_dir is required when transcode.enabled is true")
	}
	if len(c.Indexers) == 0 {
		return fmt.Errorf("at least one [[indexers]] entry is required")
	}
	for _, ix := range c.Indexers {
		if ix.Type != "torznab" && ix.Type != "torrentsyndikat-v2" {
			return fmt.Errorf("indexer %q: unsupported type %q (expected torznab or torrentsyndikat-v2)", ix.Name, ix.Type)
		}
		if ix.URL == "" {
			return fmt.Errorf("indexer %q: url is required", ix.Name)
		}
		if ix.Type == "torrentsyndikat-v2" && !strings.HasSuffix(strings.TrimRight(ix.URL, "/"), "/v2/torrents") {
			return fmt.Errorf("indexer %q: use your complete API base URL ending in /v2/torrents", ix.Name)
		}
		if ix.Type == "torrentsyndikat-v2" && ix.APIKey == "" {
			return fmt.Errorf("indexer %q: api_key is required for torrentsyndikat-v2", ix.Name)
		}
		if _, err := ix.MinDelayDuration(); err != nil {
			return fmt.Errorf("indexer %q: invalid min_delay: %w", ix.Name, err)
		}
	}
	if _, err := c.PopcornPollDuration(); err != nil {
		return fmt.Errorf("popcorn.poll_interval: %w", err)
	}
	if _, err := c.QBitPollDuration(); err != nil {
		return fmt.Errorf("qbittorrent.poll_interval: %w", err)
	}
	return nil
}

func (c Config) PopcornPollDuration() (time.Duration, error) {
	if strings.TrimSpace(c.Popcorn.PollInterval) == "" {
		return 5 * time.Minute, nil
	}
	d, err := time.ParseDuration(c.Popcorn.PollInterval)
	if err != nil || d < 15*time.Second {
		return 0, fmt.Errorf("must be a duration >= 15s")
	}
	return d, nil
}

func (c Config) QBitPollDuration() (time.Duration, error) {
	if strings.TrimSpace(c.QBittorrent.PollInterval) == "" {
		return 30 * time.Second, nil
	}
	d, err := time.ParseDuration(c.QBittorrent.PollInterval)
	if err != nil || d < 5*time.Second {
		return 0, fmt.Errorf("must be a duration >= 5s")
	}
	return d, nil
}

func (ix IndexerConfig) MinDelayDuration() (time.Duration, error) {
	if strings.TrimSpace(ix.MinDelay) == "" {
		return 3 * time.Second, nil
	}
	d, err := time.ParseDuration(ix.MinDelay)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid duration")
	}
	return d, nil
}

func expandHome(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || !strings.HasPrefix(p, "~") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}
