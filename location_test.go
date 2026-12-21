package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/RoyChong5053/TavernLab/internal/engine"
	"github.com/RoyChong5053/TavernLab/internal/settings"
)

func TestUTCOffsetLabel(t *testing.T) {
	plus8 := time.FixedZone("MYT-ish", 8*3600)
	if got := utcOffsetLabel(time.Date(2026, 12, 21, 11, 31, 0, 0, plus8)); got != "UTC+8" {
		t.Fatalf("want UTC+8, got %q", got)
	}
	if got := utcOffsetLabel(time.Date(2026, 12, 21, 11, 31, 0, 0, time.UTC)); got != "UTC" {
		t.Fatalf("want UTC, got %q", got)
	}
	neg := time.FixedZone("half", -(3*3600 + 30*60))
	if got := utcOffsetLabel(time.Date(2026, 12, 21, 11, 31, 0, 0, neg)); got != "UTC-3:30" {
		t.Fatalf("want UTC-3:30, got %q", got)
	}
}

func TestFormatAge(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{30 * time.Second, "just now"},
		{5 * time.Minute, "5 min ago"},
		{40 * time.Minute, "40 min ago"},
		{3 * time.Hour, "3h ago"},
		{24 * time.Hour, "1d ago"},
		{30 * time.Hour, "1d ago"},
	}
	for _, c := range cases {
		if got := formatAge(c.d); got != c.want {
			t.Fatalf("formatAge(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

// writeFix seeds location_latest.json + a matching geocode cache so
// renderLocationText never hits the network.
func writeFix(t *testing.T, root string, p LocationPoint) {
	t.Helper()
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(p)
	if err := os.WriteFile(locationLatestPath(root), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	g := LocationGeocode{
		Lat:       p.Lat,
		Lon:       p.Lon,
		Place:     "PJU 8",
		Hierarchy: []string{"Petaling Jaya", "PJU 8"},
	}
	gb, _ := json.Marshal(g)
	if err := os.WriteFile(locationGeocodePath(root), append(gb, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRenderLocationText(t *testing.T) {
	now := time.Date(2026, 12, 21, 11, 31, 0, 0, time.FixedZone("MYT-ish", 8*3600))
	s := settings.Defaults() // LocationEnabled, stale 30min, Asia/Kuala_Lumpur
	client := &http.Client{Timeout: time.Second}

	// Fresh: relative age only, no dwell history on disk.
	root := t.TempDir()
	writeFix(t, root, LocationPoint{Lat: 3.1578, Lon: 101.6017, Acc: 30, Tst: now.Add(-5 * time.Minute).Unix()})
	got := renderLocationText(root, s, client, now)
	want := "PJU 8, Petaling Jaya — GPS fix 5 min ago"
	if got != want {
		t.Fatalf("fresh:\n got %q\nwant %q", got, want)
	}

	// Stale (past the 30min threshold): absolute fix time + age + caveat.
	root = t.TempDir()
	fix := now.Add(-40 * time.Minute)
	writeFix(t, root, LocationPoint{Lat: 3.1578, Lon: 101.6017, Acc: 30, Tst: fix.Unix()})
	got = renderLocationText(root, s, client, now)
	fixAt := fix.In(loadTimeLocation(s.UserTimezone)).Format("2006-01-02 3:04 PM")
	want = "PJU 8, Petaling Jaya — last GPS fix " + fixAt + " local (40 min ago); user may have moved since"
	if got != want {
		t.Fatalf("stale:\n got %q\nwant %q", got, want)
	}
	if strings.Contains(got, "已过期") || strings.Contains(got, "expired") {
		t.Fatalf("stale wording must not say expired: %q", got)
	}

	// Very old (>12h): stronger caveat.
	root = t.TempDir()
	writeFix(t, root, LocationPoint{Lat: 3.1578, Lon: 101.6017, Acc: 30, Tst: now.Add(-30 * time.Hour).Unix()})
	got = renderLocationText(root, s, client, now)
	if !strings.Contains(got, "user has likely moved since") {
		t.Fatalf("very old wording: %q", got)
	}

	// Disabled: empty.
	s.LocationEnabled = false
	root = t.TempDir()
	writeFix(t, root, LocationPoint{Lat: 3.1578, Lon: 101.6017, Tst: now.Unix()})
	if got := renderLocationText(root, s, client, now); got != "" {
		t.Fatalf("disabled must render empty, got %q", got)
	}
}

// TestRenderModulesTimeAnchorFormat is the integration check: the assembled
// anchor must be the new self-describing English format — no [LIVE] claim,
// no dangling "Location:" line when no GPS fix exists.
func TestRenderModulesTimeAnchorFormat(t *testing.T) {
	root := t.TempDir() // no settings.json → Defaults (Asia/Kuala_Lumpur)
	var anchor string
	for _, m := range renderModules(root, "nobody", "Roy", engine.DefaultModules()) {
		if m.Kind == engine.KindTimeAnchor {
			anchor = m.Content
		}
	}
	if anchor == "" {
		t.Fatal("time_anchor module missing")
	}
	if strings.Contains(anchor, "[LIVE]") {
		t.Fatalf("block-level LIVE claim must be gone: %q", anchor)
	}
	if strings.Contains(anchor, "Location:") {
		t.Fatalf("dangling Location line must be pruned: %q", anchor)
	}
	if !strings.Contains(anchor, "<Current_Context>") || !strings.Contains(anchor, "Time: ") {
		t.Fatalf("unexpected anchor format: %q", anchor)
	}
	if !strings.Contains(anchor, "(UTC+8)") {
		t.Fatalf("anchor must carry the UTC offset: %q", anchor)
	}
	if !strings.Contains(anchor, "AM") && !strings.Contains(anchor, "PM") {
		t.Fatalf("time must be 12h with AM/PM: %q", anchor)
	}
	if _, err := time.LoadLocation("Asia/Kuala_Lumpur"); err != nil {
		t.Fatalf("tzdata not resolvable: %v", err)
	}
}

func TestMigrateTimeAnchorTemplates(t *testing.T) {
	mods := []engine.Module{
		{ID: "time_anchor", Template: legacyTimeAnchorTemplates[0]},
		{ID: "time_anchor", Template: legacyTimeAnchorTemplates[1]},
		{ID: "note", Template: legacyTimeAnchorTemplates[0]},            // wrong id: untouched
		{ID: "time_anchor", Template: "custom {{time}}"},                // custom: untouched
		{ID: "time_anchor", Template: engine.DefaultTimeAnchorTemplate}, // already current
	}
	out := migrateTimeAnchorTemplates(mods)
	for _, i := range []int{0, 1} {
		if out[i].Template != engine.DefaultTimeAnchorTemplate {
			t.Fatalf("legacy default #%d not migrated: %q", i, out[i].Template)
		}
	}
	if out[2].Template != legacyTimeAnchorTemplates[0] {
		t.Fatalf("non-time_anchor module was touched: %q", out[2].Template)
	}
	if out[3].Template != "custom {{time}}" {
		t.Fatalf("custom template was touched: %q", out[3].Template)
	}
	if out[4].Template != engine.DefaultTimeAnchorTemplate {
		t.Fatalf("current template was altered: %q", out[4].Template)
	}
}
