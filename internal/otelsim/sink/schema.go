package sink

import (
	"context"
	"crypto/tls"
	"embed"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"clickcannon/internal/insert"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
)

//go:embed ddl/*.sql
var ddlFS embed.FS

// DDL returns the statement that creates the table, as ClickStack defines
// it, under the given name in the given database. With a retention the
// table deletes rows older than that; zero keeps them for good.
func DDL(t Table, database, name string, retention time.Duration) string {
	b, err := ddlFS.ReadFile("ddl/" + t.String() + ".sql")
	if err != nil {
		panic("sink: no table definition for " + t.String())
	}
	var lines []string
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case strings.HasPrefix(line, "--"):
		case strings.TrimSpace(line) == "{{ttl}}":
			if ttl := TTL(t, retention); ttl != "" {
				lines = append(lines, "TTL "+ttl)
			}
		default:
			lines = append(lines, line)
		}
	}
	stmt := strings.TrimSpace(strings.Join(lines, "\n"))
	return strings.ReplaceAll(stmt, "{{table}}", QuoteTable(database, name))
}

// TTL returns the expression that has ClickHouse delete the table's rows
// once they are older than the retention, written the way the server prints
// it back, or "" for no retention. The tables are partitioned by day and
// drop whole parts (ttl_only_drop_parts), so a day goes once its last row is
// old enough.
func TTL(t Table, retention time.Duration) string {
	if retention <= 0 {
		return ""
	}
	column := "Timestamp"
	if t.Signal() == "metrics" {
		column = "TimeUnix"
	}
	n, unit := int64(retention/time.Second), "Second"
	for _, u := range []struct {
		name string
		secs int64
	}{{"Day", 86400}, {"Hour", 3600}, {"Minute", 60}} {
		if n%u.secs == 0 {
			n, unit = n/u.secs, u.name
			break
		}
	}
	return "toDateTime(" + column + ") + toInterval" + unit + "(" + strconv.FormatInt(n, 10) + ")"
}

// SameTTL reports whether two TTL expressions are the same but for spacing
// and the quoting of names.
func SameTTL(a, b string) bool {
	clean := strings.NewReplacer(" ", "", "\t", "", "\n", "", "`", "")
	return clean.Replace(a) == clean.Replace(b)
}

// QuoteTable returns database.table, quoted for a statement.
func QuoteTable(database, name string) string {
	return quoteIdent(database) + "." + quoteIdent(name)
}

func quoteIdent(s string) string {
	return "`" + strings.NewReplacer("\\", "\\\\", "`", "\\`").Replace(s) + "`"
}

func quoteString(s string) string {
	return "'" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(s) + "'"
}

// Schema looks at, and if asked creates, the tables of a ClickHouse database.
type Schema struct {
	c        *ch.Client
	database string
}

// OpenSchema connects to the ClickHouse server of an insert configuration.
// The connection does not select the database, so that it can be created.
func OpenSchema(ctx context.Context, cfg *insert.ClickHouseConfig) (*Schema, error) {
	opts := ch.Options{
		Address:     cfg.Address,
		User:        cfg.User,
		Password:    cfg.Password,
		ClientName:  "clickcannon",
		DialTimeout: 10 * time.Second,
	}
	if cfg.Secure {
		opts.TLS = &tls.Config{}
	}
	if cfg.Compression != "" {
		opts.Compression, _ = ch.CompressionString(cfg.Compression)
	}
	c, err := ch.Dial(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("connect to clickhouse at %s: %w", cfg.Address, err)
	}
	return &Schema{c: c, database: cfg.Database}, nil
}

// Close closes the connection.
func (s *Schema) Close() error { return s.c.Close() }

// Create creates the database and the given table in it, if they do not
// exist, and reports whether the table was there already. A table it creates
// deletes rows older than the retention (zero keeps them for good); one that
// was there keeps its definition.
//
// It asks the server only for what is missing. ClickHouse checks the right to
// create before it looks whether there is anything to create, so a CREATE ...
// IF NOT EXISTS for something that exists is refused to an account that may
// only write: such an account must get through here once the tables are
// there.
func (s *Schema) Create(ctx context.Context, t Table, name string, retention time.Duration) (existed bool, err error) {
	if _, existed, err = s.engine(ctx, name); err != nil || existed {
		return existed, err
	}
	have, err := s.hasDatabase(ctx)
	if err != nil {
		return false, err
	}
	if !have {
		if err := s.c.Do(ctx, ch.Query{Body: "CREATE DATABASE IF NOT EXISTS " + quoteIdent(s.database)}); err != nil {
			return false, fmt.Errorf("create database %s: %w", s.database, err)
		}
	}
	if err := s.c.Do(ctx, ch.Query{Body: DDL(t, s.database, name, retention)}); err != nil {
		return false, fmt.Errorf("create table %s.%s: %w", s.database, name, err)
	}
	return false, nil
}

// hasDatabase reports whether the database exists, as far as the account can
// see: an account sees the databases it has some right on.
func (s *Schema) hasDatabase(ctx context.Context) (bool, error) {
	var (
		names proto.ColStr
		found bool
	)
	err := s.c.Do(ctx, ch.Query{
		Body:   "SELECT name FROM system.databases WHERE name = " + quoteString(s.database),
		Result: proto.Results{{Name: "name", Data: &names}},
		OnResult: func(_ context.Context, b proto.Block) error {
			found = found || b.Rows > 0
			names.Reset()
			return nil
		},
	})
	if err != nil {
		return false, fmt.Errorf("look up database %s: %w", s.database, err)
	}
	return found, nil
}

// ttlClause finds the TTL expression in a table's engine definition, which
// ends with the settings if there are any.
var ttlClause = regexp.MustCompile(`(?s)\bTTL\s+(.*?)(?:\s+SETTINGS\b.*)?$`)

// TableTTL returns the TTL expression of a table, or "" if it has none or
// does not exist.
func (s *Schema) TableTTL(ctx context.Context, name string) (string, error) {
	engine, _, err := s.engine(ctx, name)
	if err != nil {
		return "", err
	}
	if m := ttlClause.FindStringSubmatch(engine); m != nil {
		return strings.TrimSpace(m[1]), nil
	}
	return "", nil
}

// engine returns the engine definition of a table (its engine, keys, TTL and
// settings) and whether the table exists.
func (s *Schema) engine(ctx context.Context, name string) (string, bool, error) {
	var (
		full   proto.ColStr
		engine string
		found  bool
	)
	err := s.c.Do(ctx, ch.Query{
		Body: "SELECT engine_full FROM system.tables WHERE database = " + quoteString(s.database) +
			" AND name = " + quoteString(name),
		Result: proto.Results{{Name: "engine_full", Data: &full}},
		OnResult: func(_ context.Context, b proto.Block) error {
			if b.Rows > 0 {
				engine, found = full.Row(0), true
			}
			full.Reset()
			return nil
		},
	})
	if err != nil {
		return "", false, fmt.Errorf("look up table %s.%s: %w", s.database, name, err)
	}
	return engine, found, nil
}

// Columns returns the columns of a table, or none if it does not exist.
func (s *Schema) Columns(ctx context.Context, name string) ([]TableColumn, error) {
	var (
		names, types, kinds proto.ColStr
		out                 []TableColumn
	)
	err := s.c.Do(ctx, ch.Query{
		Body: "SELECT name, type, default_kind FROM system.columns WHERE database = " + quoteString(s.database) +
			" AND table = " + quoteString(name) + " ORDER BY position",
		Result: proto.Results{
			{Name: "name", Data: &names},
			{Name: "type", Data: &types},
			{Name: "default_kind", Data: &kinds},
		},
		OnResult: func(_ context.Context, b proto.Block) error {
			for i := 0; i < b.Rows; i++ {
				out = append(out, TableColumn{Name: names.Row(i), Type: types.Row(i), DefaultKind: kinds.Row(i)})
			}
			names.Reset()
			types.Reset()
			kinds.Reset()
			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("read the columns of %s.%s: %w", s.database, name, err)
	}
	return out, nil
}

// Layout works out the layout of an existing table and checks that otelsim
// can write to it.
func (s *Schema) Layout(ctx context.Context, t Table, name string) (Layout, error) {
	cols, err := s.Columns(ctx, name)
	if err != nil {
		return Layout{}, err
	}
	return Resolve(t, s.database+"."+name, cols)
}
