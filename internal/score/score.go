package score

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"

	"popcorn-fetch/internal/config"
	"popcorn-fetch/internal/torznab"
)

// Parsed captures normalized release attributes extracted from a release title.
type Parsed struct {
	Resolution string   `json:"resolution,omitempty"` // "2160p", "1080p", "720p", "sd"
	Source     string   `json:"source,omitempty"`     // "remux", "bluray", "web-dl", "webrip", "hdtv"
	Codec      string   `json:"codec,omitempty"`      // "hevc", "h264", "av1"
	HDR        bool     `json:"hdr,omitempty"`
	Languages  []string `json:"languages,omitempty"` // e.g. "german", "dl", "ml", "english"
	Proper     bool     `json:"proper,omitempty"`
	SeasonPack bool     `json:"seasonPack,omitempty"`
}

// Evaluation is the transparent scoring result for one release candidate.
type Evaluation struct {
	Release      torznab.Release `json:"release"`
	Parsed       Parsed          `json:"parsed"`
	Accepted     bool            `json:"accepted"`
	Score        int             `json:"score"`
	Reasons      []string        `json:"reasons,omitempty"`
	RejectReason string          `json:"rejectReason,omitempty"`
}

var (
	reSeasonOnly  = regexp.MustCompile(`(?i)\bS\d{1,2}\b`)
	reEpisode     = regexp.MustCompile(`(?i)\bS\d{1,2}E\d{1,3}\b|\b\d{1,2}x\d{2}\b`)
	reTokenSplit  = regexp.MustCompile(`[^a-zA-Z0-9]+`)
)

// ParseTitle extracts resolution, source, codec, HDR, and language hints from a release name.
func ParseTitle(title string) Parsed {
	lower := strings.ToLower(title)
	tokens := reTokenSplit.Split(lower, -1)
	tokSet := make(map[string]bool, len(tokens))
	for _, t := range tokens {
		if t != "" {
			tokSet[t] = true
		}
	}

	var p Parsed
	switch {
	case tokSet["2160p"] || tokSet["4k"] || tokSet["uhd"]:
		p.Resolution = "2160p"
	case tokSet["1080p"] || tokSet["1080i"]:
		p.Resolution = "1080p"
	case tokSet["720p"]:
		p.Resolution = "720p"
	case tokSet["480p"] || tokSet["576p"] || tokSet["dvdrip"] || tokSet["dvd5"] || tokSet["dvd9"] || tokSet["sd"]:
		p.Resolution = "sd"
	}

	switch {
	case tokSet["remux"] || strings.Contains(lower, "bdremux"):
		p.Source = "remux"
	case tokSet["bluray"] || tokSet["bdrip"] || tokSet["brrip"] || tokSet["uhdblu"] || strings.Contains(lower, "blu-ray") || strings.Contains(lower, "blu.ray"):
		p.Source = "bluray"
	case strings.Contains(lower, "web-dl") || strings.Contains(lower, "web.dl") || tokSet["webdl"] || (tokSet["web"] && !tokSet["webrip"]):
		p.Source = "web-dl"
	case tokSet["webrip"] || strings.Contains(lower, "web-rip"):
		p.Source = "webrip"
	case tokSet["hdtv"] || tokSet["pdtv"]:
		p.Source = "hdtv"
	}

	switch {
	case tokSet["x265"] || tokSet["h265"] || tokSet["hevc"] || strings.Contains(lower, "h.265"):
		p.Codec = "hevc"
	case tokSet["av1"]:
		p.Codec = "av1"
	case tokSet["x264"] || tokSet["h264"] || tokSet["avc"] || strings.Contains(lower, "h.264"):
		p.Codec = "h264"
	}

	p.HDR = tokSet["hdr"] || tokSet["hdr10"] || tokSet["hdr10plus"] || tokSet["dv"] || tokSet["dovi"] || strings.Contains(lower, "dolby.vision")
	p.Proper = tokSet["proper"] || tokSet["repack"]

	// Strip WEB-DL / WEB.DL before checking for the standalone "DL" (Dual Language) token.
	noWebDL := strings.NewReplacer("web-dl", "webdl", "web.dl", "webdl").Replace(lower)
	dlTokens := reTokenSplit.Split(noWebDL, -1)
	dlTokSet := make(map[string]bool, len(dlTokens))
	for _, t := range dlTokens {
		if t != "" {
			dlTokSet[t] = true
		}
	}

	langSet := map[string]bool{}
	if tokSet["german"] || tokSet["deutsch"] || tokSet["ger"] {
		langSet["german"] = true
	}
	if dlTokSet["dl"] || tokSet["dual"] {
		langSet["dl"] = true
	}
	if tokSet["ml"] || tokSet["multi"] {
		langSet["ml"] = true
	}
	if tokSet["english"] || tokSet["eng"] {
		langSet["english"] = true
	}
	for l := range langSet {
		p.Languages = append(p.Languages, l)
	}
	sort.Strings(p.Languages)

	if reSeasonOnly.MatchString(title) && !reEpisode.MatchString(title) {
		p.SeasonPack = true
	}
	return p
}

// Evaluate scores and filters a release against QualityConfig and IndexerConfig.
func Evaluate(rel torznab.Release, kind string, q config.QualityConfig, ix config.IndexerConfig) Evaluation {
	q = q.ForKind(kind)
	parsed := ParseTitle(rel.Title)
	ev := Evaluation{Release: rel, Parsed: parsed}
	lower := strings.ToLower(rel.Title)
	tokens := reTokenSplit.Split(lower, -1)
	tokSet := make(map[string]bool, len(tokens))
	for _, t := range tokens {
		if t != "" {
			tokSet[t] = true
		}
	}
	noWebDL := strings.NewReplacer("web-dl", "webdl", "web.dl", "webdl").Replace(lower)
	dlTokSet := make(map[string]bool, len(tokens))
	for _, t := range reTokenSplit.Split(noWebDL, -1) {
		if t != "" {
			dlTokSet[t] = true
		}
	}

	// Hard rejections first.
	if q.MinSeeders > 0 && rel.Seeders < q.MinSeeders {
		ev.RejectReason = fmt.Sprintf("below min_seeders (%d < %d)", rel.Seeders, q.MinSeeders)
		return ev
	}
	if ix.FreeleechOnly && !rel.Freeleech {
		ev.RejectReason = "not freeleech"
		return ev
	}
	for _, term := range q.RejectTerms {
		t := strings.ToLower(strings.TrimSpace(term))
		if t == "" {
			continue
		}
		if tokSet[t] || (len(t) > 3 && strings.Contains(lower, t)) {
			ev.RejectReason = fmt.Sprintf("rejected term: %s", term)
			return ev
		}
	}
	for _, req := range q.MustContain {
		t := strings.ToLower(strings.TrimSpace(req))
		if t == "" {
			continue
		}
		matched := tokSet[t] || (len(t) > 2 && strings.Contains(lower, t))
		if t == "dl" {
			matched = dlTokSet["dl"] || tokSet["dual"]
		}
		if !matched {
			ev.RejectReason = fmt.Sprintf("missing required term: %s", req)
			return ev
		}
	}
	if len(q.AllowedResolutions) > 0 {
		if parsed.Resolution == "" {
			ev.RejectReason = "resolution unknown (not in allowed_resolutions)"
			return ev
		}
		allowed := false
		for _, r := range q.AllowedResolutions {
			if strings.EqualFold(strings.TrimSpace(r), parsed.Resolution) {
				allowed = true
				break
			}
		}
		if !allowed {
			ev.RejectReason = fmt.Sprintf("resolution %s not allowed", parsed.Resolution)
			return ev
		}
	}
	if len(q.RequireLanguages) > 0 {
		have := map[string]bool{}
		for _, l := range parsed.Languages {
			have[l] = true
		}
		matchedAny := false
		for _, reqLang := range q.RequireLanguages {
			if have[strings.ToLower(strings.TrimSpace(reqLang))] {
				matchedAny = true
				break
			}
		}
		if !matchedAny {
			ev.RejectReason = fmt.Sprintf("missing required language (%s)", strings.Join(q.RequireLanguages, "/"))
			return ev
		}
	}

	// Size bounds (skip max check for TV season packs, which hold many episodes).
	sizeMB := rel.SizeBytes / (1024 * 1024)
	if sizeMB > 0 {
		if kind == "movie" {
			if q.MinMovieMB > 0 && sizeMB < q.MinMovieMB {
				ev.RejectReason = fmt.Sprintf("too small (%d MB < %d MB)", sizeMB, q.MinMovieMB)
				return ev
			}
			if q.MaxMovieMB > 0 && sizeMB > q.MaxMovieMB {
				ev.RejectReason = fmt.Sprintf("too large (%d MB > %d MB)", sizeMB, q.MaxMovieMB)
				return ev
			}
		} else if kind == "tv" && !parsed.SeasonPack {
			if q.MinEpisodeMB > 0 && sizeMB < q.MinEpisodeMB {
				ev.RejectReason = fmt.Sprintf("too small (%d MB < %d MB)", sizeMB, q.MinEpisodeMB)
				return ev
			}
			if q.MaxEpisodeMB > 0 && sizeMB > q.MaxEpisodeMB {
				ev.RejectReason = fmt.Sprintf("too large (%d MB > %d MB)", sizeMB, q.MaxEpisodeMB)
				return ev
			}
		}
	}

	// Transparent additive scoring.
	ev.Accepted = true
	score := 0
	var reasons []string

	if parsed.Resolution != "" {
		if pts := rankPoints(q.PreferredResolutions, parsed.Resolution, 80, 30); pts > 0 {
			score += pts
			reasons = append(reasons, parsed.Resolution)
		}
	}
	if parsed.Source != "" {
		if pts := rankPoints(q.PreferredSources, parsed.Source, 25, 5); pts > 0 {
			score += pts
			reasons = append(reasons, parsed.Source)
		}
	}
	if parsed.Codec != "" {
		if pts := rankPoints(q.PreferredCodecs, parsed.Codec, 12, 4); pts > 0 {
			score += pts
			reasons = append(reasons, parsed.Codec)
		}
	}
	if len(q.PreferredLanguages) > 0 && len(parsed.Languages) > 0 {
		have := map[string]bool{}
		for _, l := range parsed.Languages {
			have[l] = true
		}
		for idx, pref := range q.PreferredLanguages {
			pl := strings.ToLower(strings.TrimSpace(pref))
			if have[pl] {
				pts := 35 - idx*5
				if pts < 10 {
					pts = 10
				}
				score += pts
				reasons = append(reasons, pl)
			}
		}
	}
	if parsed.Proper {
		score += 8
		reasons = append(reasons, "proper/repack")
	}
	if parsed.HDR {
		score += 4
		reasons = append(reasons, "HDR")
	}
	if rel.Freeleech && (q.PreferFreeleech || ix.PreferFreeleech) {
		score += 20
		reasons = append(reasons, "freeleech")
	}
	if rel.Deprecated {
		score -= 20
		reasons = append(reasons, "deprecated (-20)")
	}
	if rel.Seeders > 0 {
		seedPts := int(math.Min(20, math.Log2(float64(rel.Seeders)+1)*4))
		score += seedPts
		reasons = append(reasons, fmt.Sprintf("%d seeders", rel.Seeders))
	}

	ev.Score = score
	ev.Reasons = reasons
	return ev
}

// Rank evaluates and sorts all candidate releases best-first (accepted before rejected).
func Rank(releases []torznab.Release, kind string, q config.QualityConfig, indexers map[string]config.IndexerConfig) []Evaluation {
	out := make([]Evaluation, 0, len(releases))
	for _, r := range releases {
		out = append(out, Evaluate(r, kind, q, indexers[r.Indexer]))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Accepted != out[j].Accepted {
			return out[i].Accepted
		}
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Release.Seeders > out[j].Release.Seeders
	})
	return out
}

func rankPoints(prefs []string, got string, top, step int) int {
	for i, p := range prefs {
		if strings.EqualFold(strings.TrimSpace(p), got) {
			pts := top - i*step
			if pts < 5 {
				pts = 5
			}
			return pts
		}
	}
	return 0
}
