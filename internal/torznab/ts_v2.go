package torznab

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"popcorn-fetch/internal/config"
)

// TSv2Client talks directly to the Torrent-Syndikat API v2 JSON endpoints
// without needing Prowlarr or Jackett in between.
type TSv2Client struct {
	cfg      config.IndexerConfig
	http     *http.Client
	minDelay time.Duration
	mu       sync.Mutex
	lastReq  time.Time
}

func NewTSv2Client(cfg config.IndexerConfig) *TSv2Client {
	cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	delay, err := cfg.MinDelayDuration()
	if err != nil {
		delay = 3 * time.Second
	}
	return &TSv2Client{
		cfg:      cfg,
		http:     &http.Client{Timeout: 30 * time.Second},
		minDelay: delay,
	}
}

func (c *TSv2Client) Name() string                 { return c.cfg.Name }
func (c *TSv2Client) Config() config.IndexerConfig { return c.cfg }

func (c *TSv2Client) waitRateLimit(ctx context.Context) error {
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

// Search queries Torrent-Syndikat v2 video.php by searchTerm, trying the most
// specific query first (e.g. "Title 2022 S01" or "Title S02E03") and falling back
// to broader queries if earlier queries return zero matching results.
func (c *TSv2Client) Search(ctx context.Context, q Query) ([]Release, error) {
	var titles []string
	seenTitle := map[string]bool{}
	addTitle := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		k := strings.ToLower(s)
		if seenTitle[k] {
			return
		}
		seenTitle[k] = true
		titles = append(titles, s)
	}
	addTitle(q.Title)
	for _, alt := range q.AltTitles {
		addTitle(alt)
	}
	if len(titles) == 0 {
		return nil, nil
	}

	var queries []string
	addQuery := func(s string) {
		s = strings.TrimSpace(s)
		for _, existing := range queries {
			if existing == s {
				return
			}
		}
		if s != "" {
			queries = append(queries, s)
		}
	}

	for _, title := range titles {
		hasYear := q.Year > 0 && !strings.Contains(title, strconv.Itoa(q.Year))
		if q.Kind == "tv" {
			// For TV shows, search WITHOUT the year first so release groups that omit
			// the premiere year (e.g. "Slow.Horses...720p-WvF") aren't hidden by groups
			// that include it ("Slow.Horses.2022...1080p-TSCC"). Every result is still
			// strictly verified against product.tmdbId / product.year.
			// Fall back to Title+Year when title-only returns 0 matches (e.g. "From").
			switch {
			case q.Season > 0 && q.Episode > 0:
				addQuery(fmt.Sprintf("%s S%02dE%02d", title, q.Season, q.Episode))
				if hasYear {
					addQuery(fmt.Sprintf("%s %d S%02dE%02d", title, q.Year, q.Season, q.Episode))
				}
			case q.Season > 0:
				addQuery(fmt.Sprintf("%s S%02d", title, q.Season))
				if hasYear {
					addQuery(fmt.Sprintf("%s %d S%02d", title, q.Year, q.Season))
				}
			}
			addQuery(title)
			if hasYear {
				addQuery(fmt.Sprintf("%s %d", title, q.Year))
			}
		} else {
			if hasYear {
				addQuery(fmt.Sprintf("%s %d", title, q.Year))
			}
			addQuery(title)
		}
	}

	var lastErr error
	for _, term := range queries {
		page, err := c.fetchVideo(ctx, term, q, 0)
		if err != nil {
			lastErr = err
			continue
		}
		if len(page.Releases) > 0 {
			return page.Releases, nil
		}
	}
	// Release names can translate only the subtitle and drop punctuation.
	// Use a short search term for retrieval only, never for identity.
	if q.TMDbID > 0 && ctx.Err() == nil {
		term := shortSearchTerm(q)
		if term != "" && !slices.Contains(queries, term) {
			page, err := c.fetchVideo(ctx, term, q, 0)
			if err != nil {
				return nil, err
			}
			matches := slices.DeleteFunc(page.Releases, func(r Release) bool {
				return r.TMDbID != q.TMDbID
			})
			if len(matches) > 0 {
				return matches, nil
			}
		}
	}
	return nil, lastErr
}

func shortSearchTerm(q Query) string {
	title := strings.NewReplacer("'", "", "’", "").Replace(q.Title)
	for _, sep := range []string{":", " - ", " – ", " — "} {
		title, _, _ = strings.Cut(title, sep)
	}
	words := strings.Fields(normTitle(title))
	if len(words) == 0 {
		return ""
	}
	term := strings.Join(words[:min(4, len(words))], " ")
	if term == normTitle(q.Title) {
		return ""
	}
	if q.Kind == "movie" && q.Year > 0 && !strings.Contains(term, strconv.Itoa(q.Year)) {
		term += " " + strconv.Itoa(q.Year)
	}
	return term
}

// Use timestamps from the raw page. Even a page containing only rejected
// uploads must advance the cursor and count toward the time boundary.
type RecentPage struct {
	Releases             []Release
	Next, Newest, Oldest int64
}

func (c *TSv2Client) Recent(ctx context.Context, kind string, cursor int64) (RecentPage, error) {
	return c.fetchVideo(ctx, "", Query{Kind: kind}, cursor)
}

func (c *TSv2Client) fetchVideo(ctx context.Context, term string, q Query, cursor int64) (RecentPage, error) {
	if err := c.waitRateLimit(ctx); err != nil {
		return RecentPage{}, err
	}
	params := url.Values{}
	if term != "" {
		params.Set("searchTerm", term)
	} else {
		if cursor > 0 {
			params.Set("pageId", strconv.FormatInt(cursor, 10))
		}
		switch q.Kind {
		case "movie":
			params.Set("subCat", "movie")
		case "tv":
			params.Set("subCat", "series")
		default:
			return RecentPage{}, fmt.Errorf("unsupported recent category %q", q.Kind)
		}
	}
	endpoint := c.cfg.URL + "/video.php?" + params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return RecentPage{}, err
	}
	req.Header.Set("apiKey", c.cfg.APIKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "popcorn-fetch/1.0")

	resp, err := c.http.Do(req)
	if err != nil {
		return RecentPage{}, fmt.Errorf("torrentsyndikat-v2 %s request failed: %w", c.cfg.Name, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return RecentPage{}, fmt.Errorf("torrentsyndikat-v2 %s read failed: %w", c.cfg.Name, err)
	}
	if resp.StatusCode != http.StatusOK {
		return RecentPage{}, fmt.Errorf("torrentsyndikat-v2 %s HTTP %d", c.cfg.Name, resp.StatusCode)
	}
	return c.parseResponse(body, q)
}

// DownloadTorrent downloads a .torrent file from Torrent-Syndikat API v2.
func (c *TSv2Client) DownloadTorrent(ctx context.Context, downloadURL string) ([]byte, error) {
	if err := c.waitRateLimit(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("apiKey", c.cfg.APIKey)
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

type tsV2Envelope struct {
	Next    any           `json:"nextPageId"`
	Success *bool         `json:"success"`
	Error   string        `json:"error"`
	Message string        `json:"message"`
	Data    []tsV2RawItem `json:"data"`
}

type tsV2Product struct {
	PID         any    `json:"pid"`
	TitleOrigin string `json:"titleOrigin"`
	Title       string `json:"title"`
	ProductType string `json:"productType"`
	Year        any    `json:"year"`
	IMDbID      any    `json:"imdbId"`
	TMDbID      any    `json:"tmdbId"`
	TVDbID      any    `json:"tvdbId"`
}

type tsV2RawItem struct {
	ID           any          `json:"id"`
	SubCat       string       `json:"subCat"`
	Name         string       `json:"name"`
	Size         any          `json:"size"`
	Seeders      any          `json:"seeders"`
	Leechers     any          `json:"leechers"`
	Downloads    any          `json:"downloads"`
	Added        any          `json:"added"`
	Freeleech    any          `json:"freeleech"`
	Free         any          `json:"free"`
	IsPack       any          `json:"isPack"`
	IsIncomplete any          `json:"isIncomplete"`
	IsTrumped    any          `json:"isTrumped"`
	IsDeprecated any          `json:"isDeprecated"`
	Product      *tsV2Product `json:"product"`
}

var (
	reTSSeasonEp = regexp.MustCompile(`(?i)\bS(\d{1,2})E(\d{1,3})\b`)
	reTSSeason   = regexp.MustCompile(`(?i)\bS(\d{1,2})\b`)
	reHumanSize  = regexp.MustCompile(`(?i)^\s*([0-9]+(?:[.,][0-9]+)?)\s*([KMGT]?I?B)\s*$`)
	reNormStrip  = regexp.MustCompile(`[^a-z0-9]+`)
)

func (c *TSv2Client) parseResponse(data []byte, q Query) (RecentPage, error) {
	var env tsV2Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return RecentPage{}, fmt.Errorf("parse torrentsyndikat-v2 JSON from %s: %w", c.cfg.Name, err)
	}
	if env.Success != nil && !*env.Success {
		msg := env.Error
		if msg == "" {
			msg = env.Message
		}
		return RecentPage{}, fmt.Errorf("torrentsyndikat-v2 %s error: %s", c.cfg.Name, msg)
	}

	qIMDb := canonicalIMDb(q.IMDbID)
	out := make([]Release, 0, len(env.Data))
	page := RecentPage{Next: int64(anyToInt(env.Next))}
	for _, item := range env.Data {
		if added := parseFlexTime(item.Added).Unix(); added > 0 {
			page.Newest = max(page.Newest, added)
			if page.Oldest == 0 || added < page.Oldest {
				page.Oldest = added
			}
		}
		name := strings.TrimSpace(item.Name)
		idStr := anyToString(item.ID)
		if name == "" || idStr == "" {
			continue
		}
		if anyToBool(item.IsTrumped) || anyToBool(item.IsIncomplete) {
			continue
		}

		subCat := strings.ToLower(strings.TrimSpace(item.SubCat))
		if q.Kind == "movie" && subCat != "" && subCat != "movie" {
			continue
		}
		if q.Kind == "tv" && subCat != "" && subCat != "series" {
			continue
		}

		var prodTMDb, prodTVDb, prodYear int
		var prodIMDb string
		if item.Product != nil {
			prodTMDb = anyToInt(item.Product.TMDbID)
			prodTVDb = anyToInt(item.Product.TVDbID)
			prodYear = anyToInt(item.Product.Year)
			prodIMDb = canonicalIMDb(anyToString(item.Product.IMDbID))
		}

		// Authoritative ID matching when the tracker provides product IDs.
		idMatched := false
		if q.TMDbID > 0 && prodTMDb > 0 {
			if prodTMDb != q.TMDbID {
				continue
			}
			idMatched = true
		}
		if q.TVDbID > 0 && prodTVDb > 0 {
			if prodTVDb != q.TVDbID {
				continue
			}
			idMatched = true
		}
		if qIMDb != "" && prodIMDb != "" {
			if prodIMDb != qIMDb {
				continue
			}
			idMatched = true
		}

		// When not matched by external ID, verify product/release title so short
		// titles like "From" never match unrelated shows like "Notes from the Last Row".
		if !idMatched && strings.TrimSpace(q.Title) != "" {
			if !matchesTSQuery(q, name, item.Product, prodYear) {
				continue
			}
		}

		relSeason, relEp := parseTitleSeasonEp(name)
		if q.Kind == "tv" && q.Season > 0 {
			if relSeason > 0 && relSeason != q.Season {
				continue
			}
			if q.Episode > 0 && relEp > 0 && relEp != q.Episode {
				continue
			}
		}

		seeders := anyToInt(item.Seeders)
		leechers := anyToInt(item.Leechers)
		freeleech := anyToBool(item.Freeleech) || anyToBool(item.Free)
		dlFactor := 1.0
		if freeleech {
			dlFactor = 0.0
		}

		dlParams := url.Values{}
		dlParams.Set("id", idStr)
		dlParams.Set("apiKey", c.cfg.APIKey)

		kind := ""
		if item.Product != nil && !anyToBool(item.IsDeprecated) && strings.EqualFold(item.Product.ProductType, subCat) {
			switch subCat {
			case "movie":
				kind = "movie"
			case "series":
				kind = "tv"
			}
		}
		out = append(out, Release{
			DiscoveryKind:     kind,
			Indexer:           c.cfg.Name,
			GUID:              "ts-v2:" + idStr,
			Title:             name,
			DownloadURL:       c.cfg.URL + "/download.php?" + dlParams.Encode(),
			SizeBytes:         parseFlexSize(item.Size),
			Seeders:           seeders,
			Peers:             seeders + leechers,
			DownloadVolFactor: dlFactor,
			UploadVolFactor:   1,
			Freeleech:         freeleech,
			Deprecated:        anyToBool(item.IsDeprecated),
			IMDbID:            prodIMDb,
			TMDbID:            prodTMDb,
			TVDbID:            prodTVDb,
			Season:            relSeason,
			Episode:           relEp,
			PublishedAt:       parseFlexTime(item.Added),
		})
	}
	page.Releases = out
	return page, nil
}

func matchesTSQuery(q Query, releaseName string, prod *tsV2Product, prodYear int) bool {
	var wants []string
	if w := normTitle(q.Title); w != "" {
		wants = append(wants, w)
	}
	for _, alt := range q.AltTitles {
		if w := normTitle(alt); w != "" {
			wants = append(wants, w)
		}
	}
	if len(wants) == 0 {
		return true
	}
	if prod != nil && (strings.TrimSpace(prod.TitleOrigin) != "" || strings.TrimSpace(prod.Title) != "") {
		if q.Year > 0 && prodYear > 0 && absInt(prodYear-q.Year) > 1 {
			return false
		}
		for _, cand := range []string{prod.TitleOrigin, prod.Title} {
			nc := normTitle(cand)
			if nc == "" {
				continue
			}
			for _, want := range wants {
				if titlesEquivalent(want, nc) {
					return true
				}
			}
		}
		return false
	}
	// Fallback when product metadata is absent: compare normalized release prefix.
	relNorm := normTitle(releaseTitlePrefix(releaseName))
	for _, want := range wants {
		if titlesEquivalent(want, relNorm) {
			return true
		}
	}
	return false
}

func titlesEquivalent(want, got string) bool {
	if want == got {
		return true
	}
	wStrip := stripLeadingArticle(want)
	gStrip := stripLeadingArticle(got)
	if wStrip == gStrip {
		return true
	}
	// Allow franchise prefix (e.g. "star wars andor" matching "andor") only when
	// the query is not a tiny stopword and matches as a trailing word boundary,
	// OR when the localized title starts with the query followed by a subtitle.
	if len(want) >= 5 && (strings.HasSuffix(got, " "+want) || strings.HasPrefix(got, want+" ")) {
		return true
	}
	return false
}

func stripLeadingArticle(s string) string {
	for _, pfx := range []string{"the ", "a ", "an ", "der ", "die ", "das "} {
		if strings.HasPrefix(s, pfx) && len(s) > len(pfx) {
			return strings.TrimPrefix(s, pfx)
		}
	}
	return s
}

func normTitle(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer(
		"ä", "ae", "ö", "oe", "ü", "ue", "ß", "ss",
		"&", " and ",
	).Replace(s)
	s = reNormStrip.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

var reReleaseBoundary = regexp.MustCompile(`(?i)(?:^|[\s._-])(S\d{1,2}(?:E\d{1,3})?|\d{1,2}x\d{2}|(?:19|20)\d{2}|2160p|1080p|720p|480p|german|dl|ml|web|bluray|bdrip|hdtv)\b`)

func releaseTitlePrefix(name string) string {
	loc := reReleaseBoundary.FindStringIndex(name)
	if loc != nil && loc[0] > 0 {
		return name[:loc[0]]
	}
	return name
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func parseTitleSeasonEp(title string) (int, int) {
	if m := reTSSeasonEp.FindStringSubmatch(title); len(m) == 3 {
		s, _ := strconv.Atoi(m[1])
		e, _ := strconv.Atoi(m[2])
		return s, e
	}
	if m := reTSSeason.FindStringSubmatch(title); len(m) == 2 {
		s, _ := strconv.Atoi(m[1])
		return s, 0
	}
	return 0, 0
}

func anyToString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case json.Number:
		return x.String()
	default:
		return strings.TrimSpace(fmt.Sprint(x))
	}
}

func anyToInt(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}

func anyToBool(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		return s == "true" || s == "1" || s == "yes"
	default:
		return false
	}
}

func parseFlexSize(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case string:
		s := strings.TrimSpace(x)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
		if m := reHumanSize.FindStringSubmatch(s); len(m) == 3 {
			numStr := strings.ReplaceAll(m[1], ",", ".")
			val, err := strconv.ParseFloat(numStr, 64)
			if err != nil {
				return 0
			}
			switch strings.ToUpper(m[2]) {
			case "B":
				return int64(val)
			case "KB", "KIB":
				return int64(val * 1024)
			case "MB", "MIB":
				return int64(val * 1024 * 1024)
			case "GB", "GIB":
				return int64(val * 1024 * 1024 * 1024)
			case "TB", "TIB":
				return int64(val * 1024 * 1024 * 1024 * 1024)
			}
		}
	}
	return 0
}

func parseFlexTime(v any) time.Time {
	switch x := v.(type) {
	case float64:
		if x > 1e12 {
			return time.UnixMilli(int64(x)).UTC()
		}
		if x > 0 {
			return time.Unix(int64(x), 0).UTC()
		}
	case string:
		s := strings.TrimSpace(x)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			if n > 1e12 {
				return time.UnixMilli(n).UTC()
			}
			return time.Unix(n, 0).UTC()
		}
		for _, layout := range []string{
			time.RFC3339,
			"2006-01-02 15:04:05",
			"2006-01-02T15:04:05",
			"02.01.2006 15:04:05",
			"02.01.2006 15:04",
			time.RFC1123Z,
			time.RFC1123,
		} {
			if ts, err := time.Parse(layout, s); err == nil {
				return ts.UTC()
			}
		}
	}
	return time.Time{}
}

// The tracker serializes IMDb IDs as numbers, dropping significant display
// padding. Compare canonical IDs and return a usable IMDb identifier.
func canonicalIMDb(raw string) string {
	digits := strings.TrimLeft(cleanIMDbNumeric(raw), "0")
	if digits == "" {
		return ""
	}
	return "tt" + strings.Repeat("0", max(0, 7-len(digits))) + digits
}
