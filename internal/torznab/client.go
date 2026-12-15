package torznab

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"popcorn-fetch/internal/config"
)

// Release is one torrent result parsed from a Torznab XML feed.
type Release struct {
	DiscoveryKind     string    `json:"-"` // Verified category from a recent listing.
	Indexer           string    `json:"indexer"`
	GUID              string    `json:"guid"`
	Title             string    `json:"title"`
	DownloadURL       string    `json:"-"` // may contain passkey; never serialize casually
	MagnetURL         string    `json:"-"`
	InfoHash          string    `json:"infoHash,omitempty"`
	SizeBytes         int64     `json:"sizeBytes"`
	Seeders           int       `json:"seeders"`
	Peers             int       `json:"peers"`
	DownloadVolFactor float64   `json:"downloadVolumeFactor"` // 0 = freeleech, 0.5 = half-leech, 1 = normal
	UploadVolFactor   float64   `json:"uploadVolumeFactor"`
	Freeleech         bool      `json:"freeleech"`
	Deprecated        bool      `json:"deprecated,omitempty"`
	IMDbID            string    `json:"imdbId,omitempty"`
	TMDbID            int       `json:"tmdbId,omitempty"`
	TVDbID            int       `json:"tvdbId,omitempty"`
	Season            int       `json:"season,omitempty"`
	Episode           int       `json:"episode,omitempty"`
	PublishedAt       time.Time `json:"publishedAt,omitempty"`
}

// Query describes a movie or TV search against a Torznab indexer.
type Query struct {
	Kind      string // "movie" or "tv"
	Title     string
	AltTitles []string
	Year      int
	IMDbID    string
	TMDbID    int
	TVDbID    int
	Season    int // > 0 to filter season
	Episode   int // > 0 to filter episode
}

// Indexer is the common interface implemented by Torznab XML indexers and
// native JSON tracker clients (such as Torrent-Syndikat API v2).
type Indexer interface {
	Name() string
	Config() config.IndexerConfig
	Search(ctx context.Context, q Query) ([]Release, error)
	DownloadTorrent(ctx context.Context, downloadURL string) ([]byte, error)
}

// NewIndexer instantiates the appropriate indexer client based on cfg.Type.
func NewIndexer(cfg config.IndexerConfig) (Indexer, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Type)) {
	case "", "torznab":
		return NewClient(cfg), nil
	case "torrentsyndikat-v2", "torrentsyndikat", "ts-v2", "ts":
		return NewTSv2Client(cfg), nil
	default:
		return nil, fmt.Errorf("unsupported indexer type %q", cfg.Type)
	}
}

// Client is a rate-limited Torznab XML client for a single indexer.
type Client struct {
	cfg      config.IndexerConfig
	http     *http.Client
	minDelay time.Duration
	mu       sync.Mutex
	lastReq  time.Time
}

func NewClient(cfg config.IndexerConfig) *Client {
	delay, err := cfg.MinDelayDuration()
	if err != nil {
		delay = 3 * time.Second
	}
	return &Client{
		cfg:      cfg,
		http:     &http.Client{Timeout: 30 * time.Second},
		minDelay: delay,
	}
}

func (c *Client) Name() string                 { return c.cfg.Name }
func (c *Client) Config() config.IndexerConfig { return c.cfg }

func (c *Client) waitRateLimit(ctx context.Context) error {
	c.mu.Lock()
	wait := time.Until(c.lastReq.Add(c.minDelay))
	if wait > 0 {
		c.lastReq = c.lastReq.Add(c.minDelay)
	} else {
		c.lastReq = time.Now()
	}
	c.mu.Unlock()
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Search queries the Torznab indexer by external IDs first, falling back to
// title search if ID-based search returns no results.
func (c *Client) Search(ctx context.Context, q Query) ([]Release, error) {
	hasID := strings.TrimSpace(q.IMDbID) != "" || q.TMDbID > 0 || q.TVDbID > 0
	if hasID {
		params := c.baseParams(q, true)
		list, err := c.fetchFeed(ctx, params)
		if err != nil {
			return nil, err
		}
		if len(list) > 0 {
			return list, nil
		}
	}
	if strings.TrimSpace(q.Title) == "" {
		return nil, nil
	}
	params := c.baseParams(q, false)
	return c.fetchFeed(ctx, params)
}

func (c *Client) baseParams(q Query, useIDs bool) url.Values {
	v := url.Values{}
	if c.cfg.APIKey != "" {
		v.Set("apikey", c.cfg.APIKey)
	}
	if q.Kind == "tv" {
		v.Set("t", "tvsearch")
		if len(c.cfg.TVCats) > 0 {
			v.Set("cat", joinInts(c.cfg.TVCats))
		}
		if q.Season > 0 {
			v.Set("season", strconv.Itoa(q.Season))
		}
		if q.Episode > 0 {
			v.Set("ep", strconv.Itoa(q.Episode))
		}
		if useIDs {
			if q.TVDbID > 0 {
				v.Set("tvdbid", strconv.Itoa(q.TVDbID))
			}
			if q.TMDbID > 0 {
				v.Set("tmdbid", strconv.Itoa(q.TMDbID))
			}
			if imdb := cleanIMDbNumeric(q.IMDbID); imdb != "" {
				v.Set("imdbid", imdb)
			}
		} else {
			v.Set("q", strings.TrimSpace(q.Title))
		}
	} else {
		v.Set("t", "movie")
		if len(c.cfg.MovieCats) > 0 {
			v.Set("cat", joinInts(c.cfg.MovieCats))
		}
		if useIDs {
			if imdb := cleanIMDbNumeric(q.IMDbID); imdb != "" {
				v.Set("imdbid", imdb)
			}
			if q.TMDbID > 0 {
				v.Set("tmdbid", strconv.Itoa(q.TMDbID))
			}
		} else {
			term := strings.TrimSpace(q.Title)
			if q.Year > 0 {
				term = fmt.Sprintf("%s %d", term, q.Year)
			}
			v.Set("q", term)
		}
	}
	v.Set("limit", "100")
	return v
}

func (c *Client) fetchFeed(ctx context.Context, params url.Values) ([]Release, error) {
	if err := c.waitRateLimit(ctx); err != nil {
		return nil, err
	}
	sep := "?"
	if strings.Contains(c.cfg.URL, "?") {
		sep = "&"
	}
	endpoint := c.cfg.URL + sep + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "popcorn-fetch/1.0")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("torznab %s request failed: %w", c.cfg.Name, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("torznab %s read failed: %w", c.cfg.Name, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("torznab %s HTTP %d", c.cfg.Name, resp.StatusCode)
	}
	return ParseRSS(c.cfg.Name, body)
}

// DownloadTorrent fetches the .torrent payload bytes from a release URL.
func (c *Client) DownloadTorrent(ctx context.Context, downloadURL string) ([]byte, error) {
	if err := c.waitRateLimit(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "popcorn-fetch/1.0")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download torrent from %s: %w", c.cfg.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download torrent from %s: HTTP %d", c.cfg.Name, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("empty torrent payload from %s", c.cfg.Name)
	}
	return data, nil
}

type rssDoc struct {
	XMLName xml.Name `xml:"rss"`
	Error   *struct {
		Code string `xml:"code,attr"`
		Desc string `xml:"description,attr"`
	} `xml:"error"`
	Channel struct {
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

type torznabErrorDoc struct {
	XMLName xml.Name `xml:"error"`
	Code    string   `xml:"code,attr"`
	Desc    string   `xml:"description,attr"`
}

type rssItem struct {
	Title     string `xml:"title"`
	GUID      string `xml:"guid"`
	Link      string `xml:"link"`
	PubDate   string `xml:"pubDate"`
	Size      int64  `xml:"size"`
	Enclosure struct {
		URL    string `xml:"url,attr"`
		Length int64  `xml:"length,attr"`
		Type   string `xml:"type,attr"`
	} `xml:"enclosure"`
	Attrs []struct {
		Name  string `xml:"name,attr"`
		Value string `xml:"value,attr"`
	} `xml:"attr"`
}

// ParseRSS parses a Torznab/Newznab RSS XML document into Releases.
func ParseRSS(indexer string, data []byte) ([]Release, error) {
	// Check for top-level <error code="..." description="..."/>
	var errDoc torznabErrorDoc
	if xml.Unmarshal(data, &errDoc) == nil && errDoc.XMLName.Local == "error" && (errDoc.Code != "" || errDoc.Desc != "") {
		return nil, fmt.Errorf("torznab %s error %s: %s", indexer, errDoc.Code, errDoc.Desc)
	}
	var doc rssDoc
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse torznab XML from %s: %w", indexer, err)
	}
	if doc.Error != nil {
		return nil, fmt.Errorf("torznab %s error %s: %s", indexer, doc.Error.Code, doc.Error.Desc)
	}

	out := make([]Release, 0, len(doc.Channel.Items))
	for _, it := range doc.Channel.Items {
		title := strings.TrimSpace(it.Title)
		if title == "" {
			continue
		}
		rel := Release{
			Indexer:           indexer,
			GUID:              strings.TrimSpace(it.GUID),
			Title:             title,
			SizeBytes:         it.Size,
			DownloadVolFactor: 1,
			UploadVolFactor:   1,
		}
		if rel.SizeBytes <= 0 && it.Enclosure.Length > 0 {
			rel.SizeBytes = it.Enclosure.Length
		}
		dl := strings.TrimSpace(it.Enclosure.URL)
		if dl == "" {
			dl = strings.TrimSpace(it.Link)
		}
		if strings.HasPrefix(strings.ToLower(dl), "magnet:") {
			rel.MagnetURL = dl
		} else {
			rel.DownloadURL = dl
		}
		if rel.GUID == "" {
			rel.GUID = rel.Title
		}
		if it.PubDate != "" {
			for _, layout := range []string{time.RFC1123Z, time.RFC1123, time.RFC3339} {
				if ts, err := time.Parse(layout, strings.TrimSpace(it.PubDate)); err == nil {
					rel.PublishedAt = ts.UTC()
					break
				}
			}
		}

		for _, a := range it.Attrs {
			val := strings.TrimSpace(a.Value)
			switch strings.ToLower(strings.TrimSpace(a.Name)) {
			case "seeders":
				rel.Seeders, _ = strconv.Atoi(val)
			case "peers":
				rel.Peers, _ = strconv.Atoi(val)
			case "size":
				if sz, err := strconv.ParseInt(val, 10, 64); err == nil && sz > 0 {
					rel.SizeBytes = sz
				}
			case "downloadvolumefactor":
				if f, err := strconv.ParseFloat(val, 64); err == nil {
					rel.DownloadVolFactor = f
					if f == 0 {
						rel.Freeleech = true
					}
				}
			case "uploadvolumefactor":
				if f, err := strconv.ParseFloat(val, 64); err == nil {
					rel.UploadVolFactor = f
				}
			case "imdb", "imdbid":
				if val != "" {
					if !strings.HasPrefix(strings.ToLower(val), "tt") {
						val = "tt" + val
					}
					rel.IMDbID = val
				}
			case "tmdbid":
				rel.TMDbID, _ = strconv.Atoi(val)
			case "tvdbid":
				rel.TVDbID, _ = strconv.Atoi(val)
			case "season":
				rel.Season, _ = strconv.Atoi(val)
			case "episode":
				rel.Episode, _ = strconv.Atoi(val)
			case "infohash":
				rel.InfoHash = strings.ToLower(val)
			case "magneturl":
				if strings.HasPrefix(strings.ToLower(val), "magnet:") {
					rel.MagnetURL = val
				}
			}
		}
		if rel.DownloadURL == "" && rel.MagnetURL == "" {
			continue
		}
		out = append(out, rel)
	}
	return out, nil
}

func joinInts(nums []int) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ",")
}

func cleanIMDbNumeric(imdb string) string {
	imdb = strings.TrimSpace(strings.ToLower(imdb))
	imdb = strings.TrimPrefix(imdb, "tt")
	for _, r := range imdb {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return imdb
}
