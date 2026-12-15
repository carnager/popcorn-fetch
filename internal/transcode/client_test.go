package transcode

import "testing"

func TestDecideFromStatsBitrateAndResolution(t *testing.T) {
	// 3.5-hour movie at 6.0 GB -> ~3.9 Mb/s at 1080p -> should NOT transcode!
	longLean := ProbeStats{
		Files:          1,
		TotalBytes:     6 * 1024 * 1024 * 1024,
		TotalDurationS: 3.5 * 3600,
		BitrateKbps:    3900,
		MaxHeight:      1080,
	}
	if d := decideFromStats(longLean, "movies", 5500, 1080); d.NeedsTranscode {
		t.Fatalf("long 6GB movie at 3.9 Mb/s should not transcode: %+v", d)
	}

	// 90-minute movie at 6.0 GB -> ~9.1 Mb/s at 1080p -> SHOULD transcode!
	shortBloated := ProbeStats{
		Files:          1,
		TotalBytes:     6 * 1024 * 1024 * 1024,
		TotalDurationS: 90 * 60,
		BitrateKbps:    9100,
		MaxHeight:      1080,
	}
	if d := decideFromStats(shortBloated, "movies", 5500, 1080); !d.NeedsTranscode {
		t.Fatalf("90m 6GB movie at 9.1 Mb/s should transcode: %+v", d)
	}

	// 4K movie even at moderate bitrate -> SHOULD transcode due to 1080p cap.
	uhd := ProbeStats{Files: 1, BitrateKbps: 5000, MaxHeight: 2160}
	if d := decideFromStats(uhd, "movies", 5500, 1080); !d.NeedsTranscode {
		t.Fatalf("2160p movie should transcode for 1080p cap: %+v", d)
	}

	// 1080p TV episode -> SHOULD transcode to 720p via tvshows preset.
	tv1080 := ProbeStats{Files: 1, BitrateKbps: 2800, MaxHeight: 1080}
	if d := decideFromStats(tv1080, "tvshows", 3500, 720); !d.NeedsTranscode || d.Preset != "tvshows" {
		t.Fatalf("1080p TV episode should transcode with tvshows preset: %+v", d)
	}

	// Lean 720p TV episode -> should NOT transcode.
	tv720 := ProbeStats{Files: 1, BitrateKbps: 2200, MaxHeight: 720}
	if d := decideFromStats(tv720, "tvshows", 3500, 720); d.NeedsTranscode {
		t.Fatalf("lean 720p TV episode should not transcode: %+v", d)
	}
}
