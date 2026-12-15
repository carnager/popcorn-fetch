package score

import (
	"testing"

	"popcorn-fetch/internal/config"
	"popcorn-fetch/internal/torznab"
)

func TestParseAndRankQuality(t *testing.T) {
	q := config.Default().Quality
	ix := map[string]config.IndexerConfig{
		"hd": {Name: "hd", PreferFreeleech: true},
	}

	candidates := []torznab.Release{
		{
			Indexer:   "hd",
			GUID:      "cam",
			Title:     "Dune.Part.Two.2024.German.HDCAM.x264-BAD",
			SizeBytes: 2 << 30,
			Seeders:   99,
		},
		{
			Indexer:   "hd",
			GUID:      "en-web",
			Title:     "Dune.Part.Two.2024.1080p.WEB-DL.H264-EN",
			SizeBytes: 8 << 30,
			Seeders:   40,
		},
		{
			Indexer:   "hd",
			GUID:      "de-bluray-fl",
			Title:     "Dune.Part.Two.2024.German.DL.1080p.BluRay.x265-TOP",
			SizeBytes: 12 << 30,
			Seeders:   30,
			Freeleech: true,
		},
		{
			Indexer:   "hd",
			GUID:      "dead",
			Title:     "Dune.Part.Two.2024.German.DL.2160p.Remux.HEVC-DEAD",
			SizeBytes: 50 << 30,
			Seeders:   0,
		},
	}

	ranked := Rank(candidates, "movie", q, ix)
	if len(ranked) != 4 {
		t.Fatalf("expected 4 evaluations, got %d", len(ranked))
	}
	if !ranked[0].Accepted || ranked[0].Release.GUID != "de-bluray-fl" {
		t.Fatalf("expected German DL BluRay freeleech first, got %+v", ranked[0])
	}
	if !ranked[1].Accepted || ranked[1].Release.GUID != "en-web" {
		t.Fatalf("expected EN WEB-DL second, got %+v", ranked[1])
	}
	if ranked[2].Accepted || ranked[3].Accepted {
		t.Fatalf("expected CAM and 0-seeder releases to be rejected: %+v / %+v", ranked[2], ranked[3])
	}
}

func TestSeasonPackSkipsEpisodeMaxSize(t *testing.T) {
	q := config.Default().Quality
	rel := torznab.Release{
		Indexer:   "tv",
		GUID:      "pack",
		Title:     "Andor.S02.German.DL.1080p.WEB-DL.x265-GRP",
		SizeBytes: 35 << 30, // 35 GiB > MaxEpisodeMB (15000 MB), allowed for season pack
		Seeders:   15,
	}
	ev := Evaluate(rel, "tv", q, config.IndexerConfig{Name: "tv"})
	if !ev.Accepted || !ev.Parsed.SeasonPack {
		t.Fatalf("expected season pack to be accepted, got %+v", ev)
	}
}

func TestWebDLIsNotCountedAsDualLanguage(t *testing.T) {
	p := ParseTitle("Dune.Part.Two.2024.1080p.MA.WEB-DL.DDP5.1.Atmos.H.264-FREEMEN")
	if p.Source != "web-dl" {
		t.Fatalf("expected source web-dl, got %q", p.Source)
	}
	for _, l := range p.Languages {
		if l == "dl" {
			t.Fatalf("WEB-DL should not be tagged as dual language (dl): %+v", p.Languages)
		}
	}

	p2 := ParseTitle("Dune.Part.Two.2024.German.DL.1080p.WEB-DL.x265-GRP")
	hasDL := false
	for _, l := range p2.Languages {
		if l == "dl" {
			hasDL = true
		}
	}
	if !hasDL {
		t.Fatalf("expected German.DL + WEB-DL to still detect dl: %+v", p2.Languages)
	}
}

func TestPerKindQualityOverridesAndUntaggedResolution(t *testing.T) {
	q := config.Default().Quality
	q.Movies = &config.QualityOverride{
		AllowedResolutions:   []string{"1080p", "2160p"},
		PreferredResolutions: []string{"1080p", "2160p"},
	}
	q.TV = &config.QualityOverride{
		AllowedResolutions:   []string{"720p", "1080p"},
		PreferredResolutions: []string{"720p", "1080p"},
	}

	ix := map[string]config.IndexerConfig{"ts": {Name: "ts"}}

	// TV should rank 720p ahead of 1080p and reject untagged BDRip.
	tvRanked := Rank([]torznab.Release{
		{Indexer: "ts", GUID: "1080", Title: "Andor.S02E01.German.DL.1080p.WEB-DL.x265-GRP", SizeBytes: 2 << 30, Seeders: 20},
		{Indexer: "ts", GUID: "720", Title: "Andor.S02E01.German.DL.720p.WEB-DL.x265-GRP", SizeBytes: 1 << 30, Seeders: 20},
		{Indexer: "ts", GUID: "untagged", Title: "Andor.S02E01.German.BDRip.x264-GRP", SizeBytes: 500 << 20, Seeders: 20},
	}, "tv", q, ix)
	if !tvRanked[0].Accepted || tvRanked[0].Release.GUID != "720" {
		t.Fatalf("expected 720p TV episode first, got %+v", tvRanked[0])
	}
	if tvRanked[2].Accepted {
		t.Fatalf("expected untagged BDRip to be rejected, got %+v", tvRanked[2])
	}

	// Movies should rank 1080p first and reject 720p.
	movieRanked := Rank([]torznab.Release{
		{Indexer: "ts", GUID: "720", Title: "Dune.2024.German.DL.720p.BluRay.x265-GRP", SizeBytes: 4 << 30, Seeders: 20},
		{Indexer: "ts", GUID: "1080", Title: "Dune.2024.German.DL.1080p.BluRay.x265-GRP", SizeBytes: 8 << 30, Seeders: 20},
	}, "movie", q, ix)
	if !movieRanked[0].Accepted || movieRanked[0].Release.GUID != "1080" {
		t.Fatalf("expected 1080p movie first, got %+v", movieRanked[0])
	}
	if movieRanked[1].Accepted {
		t.Fatalf("expected 720p movie to be rejected under [quality.movies], got %+v", movieRanked[1])
	}
}
