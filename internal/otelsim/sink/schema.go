package sink

import (
	"context"
	"crypto/tls"
	"embed"
	"fmt"
	"strings"
	"time"

	"clickcannon/internal/insert"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
)

//go:embed ddl/*.sql
var ddlFS embed.FS

// DDL returns the statement that creates the table, as ClickStack defines
// it, under the given name in the given database.
func DDL(t Table, database, name string) string {
	b, err := ddlFS.ReadFile("ddl/" + t.String() + ".sql")
	if err != nil {
		panic("sink: no table definition for " + t.String())
	}
	var lines []string
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "--") {
			lines = append(lines, line)
		}
	}
	stmt := strings.TrimSpace(strings.Join(lines, "\n"))
	return strings.ReplaceAll(stmt, "{{table}}", quoteIdent(database)+"."+quoteIdent(name))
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
// exist.
func (s *Schema) Create(ctx context.Context, t Table, name string) error {
	if err := s.c.Do(ctx, ch.Query{Body: "CREATE DATABASE IF NOT EXISTS " + quoteIdent(s.database)}); err != nil {
		return fmt.Errorf("create database %s: %w", s.database, err)
	}
	if err := s.c.Do(ctx, ch.Query{Body: DDL(t, s.database, name)}); err != nil {
		return fmt.Errorf("create table %s.%s: %w", s.database, name, err)
	}
	return nil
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
