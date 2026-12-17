package sink

import (
	"context"
	"os"
	"strconv"
	"strings"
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

// testConfig is how to reach the test server, with a database name of the
// test's own.
func testConfig(t *testing.T) *insert.ClickHouseConfig {
	t.Helper()
	addr := os.Getenv("CLICKCANNON_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("CLICKCANNON_TEST_CLICKHOUSE is not set")
	}
	return &insert.ClickHouseConfig{
		Address:  addr,
		User:     os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_USER"),
		Password: os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_PASSWORD"),
		Secure:   os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_SECURE") == "true",
		Database: "clickcannon_test_" + strconv.FormatInt(time.Now().UnixNano(), 36),
	}
}

// openSchema connects as cfg says and drops cfg's database when the test is
// over.
func openSchema(t *testing.T, cfg *insert.ClickHouseConfig) *Schema {
	t.Helper()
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

func testSchema(t *testing.T) *Schema { return openSchema(t, testConfig(t)) }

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

// An account that may write to the tables and may create nothing gets through
// Create once the database and the tables are there: Create asks only for
// what is missing. What is missing it is refused, and the error names the
// right the account lacks.
func TestCreateAsksOnlyForWhatIsMissing(t *testing.T) {
	cfg := testConfig(t)
	admin := openSchema(t, cfg)
	ctx := context.Background()
	exec := func(sql string) error { return admin.c.Do(ctx, ch.Query{Body: sql}) }

	// The tables, made by the account the tests run as.
	const week = 7 * 24 * time.Hour
	for _, tab := range Tables {
		if _, err := admin.Create(ctx, tab, tab.DefaultName(), week); err != nil {
			t.Fatal(err)
		}
	}

	// An account that may only insert into them.
	stamp := strconv.FormatInt(time.Now().UnixNano(), 36)
	user, password := "clickcannon_test_writer_"+stamp, "Pw1!"+stamp+"aA"
	if err := exec("CREATE USER " + quoteIdent(user) + " IDENTIFIED BY " + quoteString(password)); err != nil {
		t.Skipf("the test account cannot create users: %v", err)
	}
	t.Cleanup(func() {
		if err := exec("DROP USER IF EXISTS " + quoteIdent(user)); err != nil {
			t.Errorf("drop user %s: %v", user, err)
		}
	})
	if err := exec("GRANT INSERT ON " + quoteIdent(cfg.Database) + ".* TO " + quoteIdent(user)); err != nil {
		t.Fatal(err)
	}
	as := *cfg
	as.User, as.Password = user, password
	writer, err := OpenSchema(ctx, &as)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	for _, tab := range Tables {
		name := tab.DefaultName()
		existed, err := writer.Create(ctx, tab, name, week)
		if err != nil || !existed {
			t.Errorf("%s, which exists, as an account that may only insert: existed %v, error %v", name, existed, err)
		}
		// It can see what it writes to: the columns and the retention.
		if _, err := writer.Layout(ctx, tab, name); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got, err := writer.TableTTL(ctx, name); err != nil || !SameTTL(got, TTL(tab, week)) {
			t.Errorf("%s: the account reads the TTL %q, error %v", name, got, err)
		}
	}

	// A table that is missing needs the right to create tables.
	if _, err := writer.Create(ctx, Logs, "another", 0); err == nil || !strings.Contains(err.Error(), "CREATE TABLE") {
		t.Errorf("a missing table, without the right to create tables: error %v", err)
	}
	if err := exec("GRANT CREATE TABLE ON " + quoteIdent(cfg.Database) + ".* TO " + quoteIdent(user)); err != nil {
		t.Fatal(err)
	}
	if existed, err := writer.Create(ctx, Logs, "another", 0); err != nil || existed {
		t.Errorf("a missing table, with the right to create tables and not databases: existed %v, error %v", existed, err)
	}

	// A database that is missing needs the right to create it.
	elsewhere := *cfg
	elsewhere.User, elsewhere.Password, elsewhere.Database = user, password, cfg.Database+"_none"
	other, err := OpenSchema(ctx, &elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Create(ctx, Logs, "otel_logs", 0); err == nil || !strings.Contains(err.Error(), "CREATE DATABASE") {
		t.Errorf("a missing database, without the right to create it: error %v", err)
	}
}
