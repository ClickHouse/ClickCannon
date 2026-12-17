// Package otelsim generates the telemetry of a simulated system as
// OpenTelemetry data: the metrics, logs and traces of a set of services, the
// hosts and cluster they run on and the databases, brokers and model
// providers they use.
//
// A run is described in two places. The spec (see package spec) says what to
// simulate: which units and metrics are on, how much traffic, over what time.
// The otelsim section of ClickCannon's configuration, defined here, says how
// to run it and where the data goes: ClickCannon's native ClickHouse inserts
// when insert is enabled, its OTLP exporter when otel is enabled, nowhere at
// all when neither is (a dry run that only measures).
package otelsim

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"clickcannon/internal/otelsim/sink"
	"clickcannon/internal/otelsim/world"
)

// Config is the otelsim section of ClickCannon's configuration.
type Config struct {
	Enabled bool `yaml:"enabled"`

	// Spec is the path of the spec file: what to simulate. Empty runs the
	// default spec, with every unit and metric on. `clickcannon otelsim init`
	// writes that spec out to start from.
	Spec string `yaml:"spec"`

	// Catalog is a directory holding the catalog to use in place of the one
	// compiled into the binary, as cmd/otelsim-sync writes it. It lets a
	// newer release of the OpenTelemetry specifications be tried without
	// rebuilding.
	Catalog string `yaml:"catalog"`

	// Threads is the number of generator threads. The generated data does not
	// depend on it. Zero means four, or the number of CPUs if that is less.
	Threads int `yaml:"threads"`

	// BlockRows is the number of rows a generator thread collects per table
	// before handing them to the sink. Zero means 8192.
	BlockRows int `yaml:"block_rows"`

	// CreateTables has the database and the tables created if they do not
	// exist, with ClickStack's definitions. Native inserts only.
	CreateTables bool `yaml:"create_tables"`

	// Retention is how long ClickHouse keeps the rows of a table that
	// create_tables creates, such as "7d" or "36h": the table is given a TTL
	// on its timestamp, and drops a day once the day's last row is that old.
	// Empty or "0" keeps rows for good. A table that already exists keeps the
	// retention it has. Native inserts only.
	Retention string `yaml:"retention"`

	// Tables names the tables to insert into. Native inserts only.
	Tables TablesConfig `yaml:"tables"`

	Live LiveConfig `yaml:"live"`

	// ProgressInterval is how often progress is logged. Zero means 10s.
	ProgressInterval time.Duration `yaml:"progress_interval"`

	// DrainTimeout is how long the sink is given to send what has been
	// generated once generation stops. Zero means 2m.
	DrainTimeout time.Duration `yaml:"drain_timeout"`
}

// TablesConfig names the tables of the native sink. An empty name means the
// table's name in the OpenTelemetry Collector's ClickHouse exporter and in
// ClickStack: otel_logs, otel_traces, otel_metrics_gauge, otel_metrics_sum
// and otel_metrics_histogram. For logs and traces, insert.clickhouse's
// logs_table and traces_table are used when set.
type TablesConfig struct {
	Logs             string `yaml:"logs"`
	Traces           string `yaml:"traces"`
	MetricsGauge     string `yaml:"metrics_gauge"`
	MetricsSum       string `yaml:"metrics_sum"`
	MetricsHistogram string `yaml:"metrics_histogram"`
}

// name returns the configured name of a table, or "".
func (t *TablesConfig) name(table sink.Table) string {
	switch table {
	case sink.Logs:
		return t.Logs
	case sink.Traces:
		return t.Traces
	case sink.Gauge:
		return t.MetricsGauge
	case sink.Sum:
		return t.MetricsSum
	case sink.Histogram:
		return t.MetricsHistogram
	}
	return ""
}

// LiveConfig tunes live generation, which follows the clock once the
// backfill is done (the spec's time.live).
type LiveConfig struct {
	// Lag is how far behind the clock live data is written: a second of
	// simulated time is generated once it is over, plus this. It stands for
	// the delay of a real pipeline, and keeps every timestamp in the past.
	// Zero means 2s.
	Lag time.Duration `yaml:"lag"`

	// FlushInterval is how often rows are handed to the sink in live mode,
	// whether or not a block is full. Zero means 1s.
	FlushInterval time.Duration `yaml:"flush_interval"`
}

// Defaults.
const (
	defaultBlockRows        = 8192
	defaultLag              = 2 * time.Second
	defaultFlushInterval    = time.Second
	defaultProgressInterval = 10 * time.Second
	defaultDrainTimeout     = 2 * time.Minute
	// defaultLiveBatchAge is insert.batch_max_age for a live run that does
	// not set it.
	defaultLiveBatchAge = 5 * time.Second
	maxThreads          = 256
)

// Validate checks the section.
func (c *Config) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.Threads < 0 || c.Threads > maxThreads {
		return errors.New("threads must be between 0 and 256")
	}
	if c.BlockRows < 0 || c.BlockRows > 1_000_000 {
		return errors.New("block_rows must be between 0 and 1000000")
	}
	if c.Live.Lag < 0 {
		return errors.New("live: lag must not be negative")
	}
	if c.Live.FlushInterval < 0 {
		return errors.New("live: flush_interval must not be negative")
	}
	if c.ProgressInterval < 0 {
		return errors.New("progress_interval must not be negative")
	}
	if c.DrainTimeout < 0 {
		return errors.New("drain_timeout must not be negative")
	}
	if _, err := c.retention(); err != nil {
		return err
	}
	seen := map[string]sink.Table{}
	for _, t := range sink.Tables {
		name := c.Tables.name(t)
		if name == "" {
			continue
		}
		if other, dup := seen[name]; dup {
			return errors.New("tables: " + other.String() + " and " + t.String() + " are both " + name)
		}
		seen[name] = t
	}
	return nil
}

// retention returns the retention as a duration, zero for none.
func (c *Config) retention() (time.Duration, error) {
	r := strings.TrimSpace(c.Retention)
	if r == "" || r == "0" {
		return 0, nil
	}
	d, err := world.ParseDuration(r)
	if err != nil || d <= 0 || d%time.Second != 0 {
		return 0, fmt.Errorf(`retention %q is not a duration such as "7d" or "36h"`, c.Retention)
	}
	return d, nil
}

// withDefaults returns the section with its unset tunables filled in.
func (c Config) withDefaults() Config {
	if c.Threads <= 0 {
		c.Threads = min(4, runtime.NumCPU())
	}
	if c.BlockRows <= 0 {
		c.BlockRows = defaultBlockRows
	}
	if c.Live.Lag <= 0 {
		c.Live.Lag = defaultLag
	}
	if c.Live.FlushInterval <= 0 {
		c.Live.FlushInterval = defaultFlushInterval
	}
	if c.ProgressInterval <= 0 {
		c.ProgressInterval = defaultProgressInterval
	}
	if c.DrainTimeout <= 0 {
		c.DrainTimeout = defaultDrainTimeout
	}
	return c
}
