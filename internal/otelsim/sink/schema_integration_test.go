package sink

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"clickcannon/internal/insert"

	"github.com/ClickHouse/ch-go"
)

// These tests create tables on a real ClickHouse server. Set
// CLICKCANNON_TEST_CLICKHOUSE to its native-protocol address (host:port), and
// CLICKCANNON_TEST_CLICKHOUSE_USER, _PASSWORD and _SECURE if it needs them;
// without the address they are skipped. The tests work in a database of their
// own, which they create and drop.

func testSchema(t *testing.T) *Schema {
	t.Helper()
	addr := os.Getenv("CLICKCANNON_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("CLICKCANNON_TEST_CLICKHOUSE is not set")
	}
	cfg := &insert.ClickHouseConfig{
		Address:  addr,
		User:     os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_USER"),
		Password: os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_PASSWORD"),
		Secure:   os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_SECURE") == "true",
		Database: "clickcannon_test_" + strconv.FormatInt(time.Now().UnixNano(), 36),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := OpenSchema(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.c.Do(context.Background(), ch.Query{Body: "DROP DATABASE IF EXISTS " + quoteIdent(cfg.Database) + " SYNC"}); err != nil {
			t.Errorf("drop %s: %v", cfg.Database, err)
		}
		s.Close()
	})
	return s
}

// A table created with a retention has, on the server, exactly the TTL that
// TTL writes, so that a later run can tell whether a table has the retention
// it is asked for. One created without a retention has none, and creating a
// table again leaves it as it is.
func TestCreateWithRetention(t *testing.T) {
	s := testSchema(t)
	ctx := context.Background()
	const week = 7 * 24 * time.Hour

	for _, tab := range Tables {
		name := tab.DefaultName()
		if ttl, err := s.TableTTL(ctx, name); err != nil || ttl != "" {
			t.Fatalf("%s before it exists: TTL %q, error %v", name, ttl, err)
		}
		existed, err := s.Create(ctx, tab, name, week)
		if err != nil || existed {
			t.Fatalf("%s: created: existed %v, error %v", name, existed, err)
		}
		got, err := s.TableTTL(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if want := TTL(tab, week); !SameTTL(got, want) {
			t.Errorf("%s: the server has the TTL %q; TTL writes %q", name, got, want)
		}
		if _, err := s.Layout(ctx, tab, name); err != nil {
			t.Errorf("%s: %v", name, err)
		}

		// Asking again, with another retention, changes nothing.
		existed, err = s.Create(ctx, tab, name, 36*time.Hour)
		if err != nil || !existed {
			t.Errorf("%s: created again: existed %v, error %v", name, existed, err)
		}
		if again, err := s.TableTTL(ctx, name); err != nil || again != got {
			t.Errorf("%s: after creating again the TTL is %q (error %v); it was %q", name, again, err, got)
		}

		// Other units of time read back the same way.
		for i, retention := range []time.Duration{36 * time.Hour, 90 * time.Minute, 90 * time.Second} {
			other := name + "_" + strconv.Itoa(i)
			if _, err := s.Create(ctx, tab, other, retention); err != nil {
				t.Fatal(err)
			}
			got, err := s.TableTTL(ctx, other)
			if err != nil {
				t.Fatal(err)
			}
			if want := TTL(tab, retention); !SameTTL(got, want) {
				t.Errorf("%s, %s: the server has the TTL %q; TTL writes %q", other, retention, got, want)
			}
		}

		plain := name + "_plain"
		if _, err := s.Create(ctx, tab, plain, 0); err != nil {
			t.Fatal(err)
		}
		if ttl, err := s.TableTTL(ctx, plain); err != nil || ttl != "" {
			t.Errorf("%s, created without a retention: TTL %q, error %v", plain, ttl, err)
		}
	}
}
