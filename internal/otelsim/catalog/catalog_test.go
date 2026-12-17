package catalog

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadEmbedded(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, name := range []string{"semconv", "genai", "collector-contrib"} {
		if c.Lock.Version(name) == "" {
			t.Errorf("lock has no version for %s", name)
		}
	}
	if len(c.Groups) < 50 {
		t.Fatalf("only %d groups loaded", len(c.Groups))
	}

	// Units a user is most likely to reach for must exist and be populated.
	for id, min := range map[string]int{
		"kafka": 10, "postgresql": 30, "mysql": 50, "sqlserver": 80, "oracledb": 100,
		"redis": 40, "host": 80, "kubernetes": 150, "http": 5, "jvm": 20, "gen_ai": 10,
	} {
		u := c.Unit(id)
		if u == nil {
			t.Errorf("unit %q is missing", id)
			continue
		}
		if len(u.Metrics) < min {
			t.Errorf("unit %q has %d metrics, want at least %d", id, len(u.Metrics), min)
		}
	}

	seenUnit := map[string]bool{}
	total := 0
	for _, u := range c.Units {
		if seenUnit[u.ID] {
			t.Errorf("duplicate unit %q", u.ID)
		}
		seenUnit[u.ID] = true
		if u.Title == "" || u.Category == "" {
			t.Errorf("unit %q lacks a title or category", u.ID)
		}
		names := map[string]bool{}
		for _, m := range u.Metrics {
			total++
			if names[m.Name] {
				t.Errorf("unit %q lists metric %q twice", u.ID, m.Name)
			}
			names[m.Name] = true
			switch m.Instrument {
			case InstrumentGauge, InstrumentCounter, InstrumentUpDownCounter, InstrumentHistogram:
			default:
				t.Errorf("%s/%s: bad instrument %q", u.ID, m.Name, m.Instrument)
			}
			if m.ValueType != "int" && m.ValueType != "double" {
				t.Errorf("%s/%s: bad value type %q", u.ID, m.Name, m.ValueType)
			}
			// Every attribute a metric refers to must be defined in its group.
			for _, list := range [][]string{m.Attributes, m.Conditional, m.OptIn} {
				for _, ref := range list {
					if m.Group.Attr(ref) == nil {
						t.Errorf("%s/%s: attribute %q is not defined in group %s", u.ID, m.Name, ref, m.Group.ID)
					}
				}
			}
		}
	}
	if total < 1500 {
		t.Errorf("only %d metrics across all units", total)
	}
	t.Logf("%d units, %d metrics", len(c.Units), total)
}

// Every pattern in the unit map should still match an upstream group. A
// failure here after a sync means an upstream source was renamed or removed
// and unitmap.yaml needs a matching edit.
func TestUnitMapPatternsMatch(t *testing.T) {
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	data, err := os.ReadFile("unitmap.yaml")
	if err != nil {
		t.Fatal(err)
	}
	um, err := ParseUnitMap(data)
	if err != nil {
		t.Fatal(err)
	}
	if un := c.UnmatchedPatterns(um); len(un) > 0 {
		t.Errorf("unit map patterns match no group: %v", un)
	}
	known := map[string]bool{}
	for _, cat := range um.Categories {
		known[cat] = true
	}
	for id, u := range um.Units {
		if !known[u.Category] {
			t.Errorf("unit %q has unknown category %q", id, u.Category)
		}
	}
}

// A catalog written to a directory, as the sync writes one, loads back as
// the same catalog; a unitmap.yaml beside the data directory replaces the
// built-in unit map.
func TestLoadDir(t *testing.T) {
	built, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	data := filepath.Join(root, "data")
	if err := built.WriteDir(data); err != nil {
		t.Fatal(err)
	}
	c, err := LoadDir(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Groups) != len(built.Groups) || len(c.Units) != len(built.Units) || !reflect.DeepEqual(c.Lock, built.Lock) {
		t.Fatalf("read back %d groups and %d units; the built-in catalog has %d and %d", len(c.Groups), len(c.Units), len(built.Groups), len(built.Units))
	}
	for i, u := range built.Units {
		got := c.Units[i]
		if got.ID != u.ID || got.Category != u.Category || len(got.Metrics) != len(u.Metrics) || len(got.Events) != len(u.Events) {
			t.Errorf("unit %s read back as %s (%s) with %d metrics and %d events", u.ID, got.ID, got.Category, len(got.Metrics), len(got.Events))
		}
	}

	// The built-in unit map applies when the directory has none of its own.
	um, err := ReadUnitMap(data)
	if err != nil {
		t.Fatalf("the built-in unit map: %v", err)
	}
	if _, ok := um.Units["kafka"]; !ok {
		t.Error("the built-in unit map has no kafka")
	}
	own := "categories: [database, other]\nunits:\n  pg:\n    title: Postgres\n    category: database\n    groups: [receiver/postgresql]\n"
	if err := os.WriteFile(filepath.Join(root, "unitmap.yaml"), []byte(own), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err = LoadDir(data)
	if err != nil {
		t.Fatal(err)
	}
	pg := c.Unit("pg")
	if pg == nil || pg.Title != "Postgres" || len(pg.Metrics) == 0 || c.Unit("postgresql") != nil {
		t.Errorf("with a unit map of its own the catalog has pg = %v and postgresql = %v", pg, c.Unit("postgresql"))
	}
	// Groups the map does not mention still become units.
	if u := c.Unit("redis"); u == nil || u.Category != "other" {
		t.Errorf("redis, which the map does not mention, is %+v", u)
	}

	if err := os.WriteFile(filepath.Join(root, "unitmap.yaml"), []byte("units: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDir(data); err == nil || !strings.Contains(err.Error(), filepath.Join(root, "unitmap.yaml")) {
		t.Errorf("a broken unit map: %v; want an error naming the file", err)
	}

	// A directory that holds no catalog.
	if _, err := LoadDir(filepath.Join(root, "nope")); err == nil {
		t.Error("a directory with no catalog loads")
	}
	if empty, err := LoadGroupsDir(filepath.Join(root, "nope")); err != nil || len(empty.Groups) != 0 {
		t.Errorf("the groups of a directory with no catalog: %v, %v", empty, err)
	}
}
