package otelsim

import (
	"bytes"
	"context"
	"crypto/tls"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"clickcannon/internal/insert"
	"clickcannon/internal/otelsim/sink"
	"clickcannon/internal/otelsim/spec"

	"github.com/ClickHouse/ch-go"
)

func TestRetentionSetting(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"": 0, "0": 0, " 0 ": 0, "7d": 7 * 24 * time.Hour, " 7d ": 7 * 24 * time.Hour, "36h": 36 * time.Hour,
		"1.5d": 36 * time.Hour, "90m": 90 * time.Minute, "45s": 45 * time.Second,
	} {
		c := Config{Enabled: true, Retention: in}
		got, err := c.retention()
		if err != nil || got != want {
			t.Errorf("retention %q: %v, error %v; want %v", in, got, err, want)
		}
		if err := c.Validate(); err != nil {
			t.Errorf("retention %q: %v", in, err)
		}
	}
	for _, in := range []string{"7", "week", "-1d", "1.5s", "7 days", "d"} {
		c := Config{Enabled: true, Retention: in}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "retention") {
			t.Errorf("retention %q: error %v; want one about the retention", in, err)
		}
	}
}

// A retention that cannot be applied says so instead of being ignored.
func TestRetentionWithoutTablesToCreate(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	cfg := Config{Enabled: true, Retention: "7d", Spec: writeSpec(t, func(sp *spec.Spec) {
		sp.Signals.Traces, sp.Signals.Logs = false, false
		sp.Time.Backfill = "2m"
	})}
	if _, err := New(context.Background(), log, Options{Config: cfg, Now: testNow}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "otelsim.retention has no effect on this run") {
		t.Errorf("a dry run with a retention does not say that it has no effect:\n%s", buf.String())
	}

	buf.Reset()
	cfg.Retention = ""
	if _, err := New(context.Background(), log, Options{Config: cfg, Now: testNow}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "retention") {
		t.Errorf("a run without a retention talks about one:\n%s", buf.String())
	}
}

// With native inserts and create_tables, a run gives the tables it creates
// the retention, leaves tables that are already there alone and says how
// they differ, and warns when its own backfill is older than the retention.
// It needs a ClickHouse server: see CLICKCANNON_TEST_CLICKHOUSE in
// internal/insert.
func TestRetentionOnTheServer(t *testing.T) {
	addr := os.Getenv("CLICKCANNON_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("CLICKCANNON_TEST_CLICKHOUSE is not set")
	}
	ins := &insert.Config{Enabled: true, Threads: 1, BatchSize: 10000, ClickHouse: insert.ClickHouseConfig{
		Address:  addr,
		User:     os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_USER"),
		Password: os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_PASSWORD"),
		Secure:   os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_SECURE") == "true",
		Database: "clickcannon_test_" + strconv.FormatInt(time.Now().UnixNano(), 36),
	}}
	opts := ch.Options{Address: addr, User: ins.ClickHouse.User, Password: ins.ClickHouse.Password, DialTimeout: 10 * time.Second}
	if ins.ClickHouse.Secure {
		opts.TLS = &tls.Config{}
	}
	ctx := context.Background()
	t.Cleanup(func() {
		c, err := ch.Dial(ctx, opts)
		if err != nil {
			t.Errorf("connect to drop %s: %v", ins.ClickHouse.Database, err)
			return
		}
		defer c.Close()
		if err := c.Do(ctx, ch.Query{Body: "DROP DATABASE IF EXISTS `" + ins.ClickHouse.Database + "` SYNC"}); err != nil {
			t.Errorf("drop %s: %v", ins.ClickHouse.Database, err)
		}
	})
	ttls := func() map[sink.Table]string {
		t.Helper()
		schema, err := sink.OpenSchema(ctx, &ins.ClickHouse)
		if err != nil {
			t.Fatal(err)
		}
		defer schema.Close()
		out := map[sink.Table]string{}
		for _, tab := range sink.Tables {
			if out[tab], err = schema.TableTTL(ctx, tab.DefaultName()); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	cfg := Config{Enabled: true, CreateTables: true, Retention: "7d", Spec: writeSpec(t, func(sp *spec.Spec) { sp.Time.Backfill = "2m" })}

	// The first run creates the tables, with the retention, and has nothing
	// to say about it.
	if _, err := New(ctx, log, Options{Config: cfg, Insert: ins, Now: testNow}); err != nil {
		t.Fatal(err)
	}
	for tab, ttl := range ttls() {
		if want := sink.TTL(tab, 7*24*time.Hour); !sink.SameTTL(ttl, want) {
			t.Errorf("%s was created with the TTL %q; want %q", tab, ttl, want)
		}
	}
	if strings.Contains(buf.String(), "level=WARN") {
		t.Errorf("creating the tables with a retention warns:\n%s", buf.String())
	}

	// The same again finds them as it wants them.
	buf.Reset()
	if _, err := New(ctx, log, Options{Config: cfg, Insert: ins, Now: testNow}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "level=WARN") {
		t.Errorf("finding the tables with the retention asked for warns:\n%s", buf.String())
	}

	// Another retention is not applied to them: the run says what they have
	// and how to change it.
	buf.Reset()
	cfg.Retention = "36h"
	if _, err := New(ctx, log, Options{Config: cfg, Insert: ins, Now: testNow}); err != nil {
		t.Fatal(err)
	}
	for tab, ttl := range ttls() {
		if want := sink.TTL(tab, 7*24*time.Hour); !sink.SameTTL(ttl, want) {
			t.Errorf("%s now has the TTL %q; it should have kept %q", tab, ttl, want)
		}
	}
	for _, tab := range sink.Tables {
		alter := "ALTER TABLE `" + ins.ClickHouse.Database + "`.`" + tab.DefaultName() + "` MODIFY TTL " + sink.TTL(tab, 36*time.Hour)
		if !strings.Contains(buf.String(), alter) {
			t.Errorf("the run does not say how to change %s (%s):\n%s", tab, alter, buf.String())
		}
	}
	if got := strings.Count(buf.String(), "keeps its own retention"); got != int(sink.NumTables) {
		t.Errorf("%d warnings about tables that keep their retention; want %d:\n%s", got, sink.NumTables, buf.String())
	}

	// A backfill that starts before the retention does is pointed out.
	buf.Reset()
	cfg.Retention = "1m"
	if _, err := New(ctx, log, Options{Config: cfg, Insert: ins, Now: testNow}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "the backfill starts further back than otelsim.retention") {
		t.Errorf("a backfill older than the retention is not pointed out:\n%s", buf.String())
	}
}
