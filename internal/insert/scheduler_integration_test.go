package insert

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"os"
	"strconv"
	"testing"
	"time"

	"clickcannon/internal/block"
	"clickcannon/internal/metrics"

	"github.com/ClickHouse/ch-go"
	"github.com/ClickHouse/ch-go/proto"
)

// These tests insert into a real ClickHouse server. Set
// CLICKCANNON_TEST_CLICKHOUSE to its native-protocol address (host:port), and
// CLICKCANNON_TEST_CLICKHOUSE_USER, _PASSWORD and _SECURE if it needs them;
// without the address the tests are skipped. Each test works in a database of
// its own, which it creates and drops.

func testServer(t *testing.T) *ClickHouseConfig {
	t.Helper()
	addr := os.Getenv("CLICKCANNON_TEST_CLICKHOUSE")
	if addr == "" {
		t.Skip("CLICKCANNON_TEST_CLICKHOUSE is not set")
	}
	cfg := &ClickHouseConfig{
		Address:  addr,
		User:     os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_USER"),
		Password: os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_PASSWORD"),
		Secure:   os.Getenv("CLICKCANNON_TEST_CLICKHOUSE_SECURE") == "true",
		Database: "clickcannon_test_" + strconv.FormatInt(time.Now().UnixNano(), 36),
	}
	exec(t, cfg, "CREATE DATABASE `"+cfg.Database+"`")
	t.Cleanup(func() { exec(t, cfg, "DROP DATABASE IF EXISTS `"+cfg.Database+"` SYNC") })
	exec(t, cfg, "CREATE TABLE `"+cfg.Database+"`.t (n UInt64, s String) ENGINE = MergeTree ORDER BY n")
	return cfg
}

func dialTest(t *testing.T, cfg *ClickHouseConfig) *ch.Client {
	t.Helper()
	opts := ch.Options{Address: cfg.Address, User: cfg.User, Password: cfg.Password, DialTimeout: 10 * time.Second}
	if cfg.Secure {
		opts.TLS = &tls.Config{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := ch.Dial(ctx, opts)
	if err != nil {
		t.Fatalf("connect to %s: %v", cfg.Address, err)
	}
	return c
}

func exec(t *testing.T, cfg *ClickHouseConfig, stmt string) {
	t.Helper()
	c := dialTest(t, cfg)
	defer c.Close()
	if err := c.Do(context.Background(), ch.Query{Body: stmt}); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
}

// tableStats returns the number of rows in the test table, the number of
// distinct values of n and their sum.
func tableStats(t *testing.T, cfg *ClickHouseConfig) (rows, distinct, sum uint64) {
	t.Helper()
	c := dialTest(t, cfg)
	defer c.Close()
	var a, b, s proto.ColUInt64
	err := c.Do(context.Background(), ch.Query{
		Body:   "SELECT count() AS a, uniqExact(n) AS b, sum(n) AS s FROM `" + cfg.Database + "`.t",
		Result: proto.Results{{Name: "a", Data: &a}, {Name: "b", Data: &b}, {Name: "s", Data: &s}},
	})
	if err != nil {
		t.Fatalf("count the rows: %v", err)
	}
	return a[0], b[0], s[0]
}

// testBlock is a block of the test table.
type testBlock struct {
	n     proto.ColUInt64
	s     proto.ColStr
	input proto.Input
}

func newTestBlock() block.SharedColumns {
	b := &testBlock{}
	b.input = proto.Input{{Name: "n", Data: &b.n}, {Name: "s", Data: &b.s}}
	return b
}

func (b *testBlock) Reset()                                    { b.n.Reset(); b.s.Reset() }
func (b *testBlock) Results() proto.Results                    { return nil }
func (b *testBlock) Input() proto.Input                        { return b.input }
func (b *testBlock) FirstTimestamp() time.Time                 { return time.Time{} }
func (b *testBlock) LastTimestamp() time.Time                  { return time.Time{} }
func (b *testBlock) UpdateDate()                               {}
func (b *testBlock) ShiftTimestamp(_ block.ReplayTimeSnapshot) {}
func (b *testBlock) UpdateTimestampNow()                       {}
func (b *testBlock) UpdateTimestampMinute()                    {}
func (b *testBlock) MutateIDs(_ int)                           {}

// testPool is a fixed set of blocks.
type testPool struct{ free chan block.SharedColumns }

func newTestPool(size int) *testPool {
	p := &testPool{free: make(chan block.SharedColumns, size)}
	for i := 0; i < size; i++ {
		p.free <- newTestBlock()
	}
	return p
}

func (p *testPool) Stats() (int, int)             { return len(p.free), cap(p.free) }
func (p *testPool) Acquire() block.SharedColumns  { return <-p.free }
func (p *testPool) Release(b block.SharedColumns) { p.free <- b }
func (p *testPool) TotalRetired() int64           { return 0 }

// fill takes a block from the pool and puts rows numbered from first in it.
func (p *testPool) fill(first, rows int) block.SharedColumns {
	b := p.Acquire().(*testBlock)
	b.Reset()
	for i := 0; i < rows; i++ {
		b.n.Append(uint64(first + i))
		b.s.Append("row " + strconv.Itoa(first+i))
	}
	return b
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// Every block queued is inserted once, however the INSERTs are cut up and
// however often workers are replaced: a worker that retires must not lose
// the block that arrives while the scheduler looks at the queue.
func TestSchedulerInsertsEveryBlock(t *testing.T) {
	srv := testServer(t)
	// Not many blocks: a server with async_insert on, the default in recent
	// versions, holds each small INSERT for a fraction of a second.
	const (
		blocks    = 60
		blockRows = 40
	)
	for _, tc := range []struct {
		name string
		cfg  Config
		gap  time.Duration // between blocks
	}{
		{"one insert a block, workers retire after each", Config{Threads: 4, BatchSize: 1, WorkerRetirementBatches: 1}, 0},
		{"a few blocks an insert", Config{Threads: 3, BatchSize: 100, WorkerRetirementBatches: 2}, 0},
		{"a slow source, workers retire after each", Config{Threads: 2, BatchSize: 1, WorkerRetirementBatches: 1}, 200 * time.Microsecond},
		{"one long insert", Config{Threads: 1, BatchSize: 1 << 30}, 0},
	} {
		exec(t, srv, "TRUNCATE TABLE `"+srv.Database+"`.t")
		began := time.Now()
		tc.cfg.Enabled, tc.cfg.ClickHouse = true, *srv
		if err := tc.cfg.Validate(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		pool := newTestPool(8)
		queue := make(chan block.SharedColumns, 8)
		done := make(chan error, 1)
		go func() {
			done <- NewScheduler(quietLog(), &tc.cfg, "t", newTestBlock, pool, queue, metrics.NewDisabledStore()).Run(context.Background())
		}()
		for i := 0; i < blocks; i++ {
			queue <- pool.fill(i*blockRows, blockRows)
			if tc.gap > 0 {
				time.Sleep(tc.gap)
			}
		}
		close(queue)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
		case <-time.After(60 * time.Second):
			t.Fatalf("%s: the scheduler did not finish", tc.name)
		}
		t.Logf("%s: %s", tc.name, time.Since(began).Round(time.Millisecond))
		const want = blocks * blockRows
		rows, distinct, sum := tableStats(t, srv)
		if rows != want || distinct != want || sum != uint64(want)*(want-1)/2 {
			t.Errorf("%s: the table has %d rows, %d distinct, summing to %d; want %d rows numbered from 0", tc.name, rows, distinct, sum, want)
		}
		if free, size := pool.Stats(); free != size {
			t.Errorf("%s: %d of %d blocks are back in the pool", tc.name, free, size)
		}
	}
}

// A worker given a block by the scheduler sends it before it reads the
// queue, and gives it back to the pool.
func TestWorkerSendsFirstBlock(t *testing.T) {
	srv := testServer(t)
	cfg := Config{Enabled: true, Threads: 1, BatchSize: 1 << 30, ClickHouse: *srv}
	pool := newTestPool(2)
	queue := make(chan block.SharedColumns, 2)
	w := newWorker(0, quietLog(), &cfg, nil, newTestBlock, pool, "t", queue, metrics.NewDisabledStore())
	w.first = pool.fill(0, 25)
	queue <- pool.fill(25, 25)
	close(queue)
	if err := w.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w.first != nil {
		t.Error("the worker still holds the block it was given")
	}
	if rows, distinct, sum := tableStats(t, srv); rows != 50 || distinct != 50 || sum != 50*49/2 {
		t.Errorf("the table has %d rows, %d distinct, summing to %d; want rows 0 to 49", rows, distinct, sum)
	}
	if free, size := pool.Stats(); free != size {
		t.Errorf("%d of %d blocks are back in the pool", free, size)
	}

	// A worker that cannot connect keeps the block for the next one.
	bad := cfg
	bad.ClickHouse.Address = "127.0.0.1:1"
	w = newWorker(0, quietLog(), &bad, nil, newTestBlock, pool, "t", make(chan block.SharedColumns), metrics.NewDisabledStore())
	blk := pool.fill(100, 5)
	w.first = blk
	if err := w.Run(context.Background()); err == nil {
		t.Fatal("a worker with nothing to connect to ran")
	}
	if w.first != blk {
		t.Error("a worker that failed to connect lost the block it was given")
	}
	pool.Release(blk)
}

// With batch_max_age an INSERT ends once it has been open that long, so the
// rows of a source too slow to fill a batch still show up promptly. Without
// it they show up when the source stops.
func TestBatchMaxAge(t *testing.T) {
	srv := testServer(t)
	for _, age := range []time.Duration{300 * time.Millisecond, 0} {
		exec(t, srv, "TRUNCATE TABLE `"+srv.Database+"`.t")
		cfg := Config{Enabled: true, Threads: 1, BatchSize: 1 << 30, BatchMaxAge: age, ClickHouse: *srv}
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		pool := newTestPool(4)
		queue := make(chan block.SharedColumns, 4)
		done := make(chan error, 1)
		go func() {
			done <- NewScheduler(quietLog(), &cfg, "t", newTestBlock, pool, queue, metrics.NewDisabledStore()).Run(context.Background())
		}()

		// A block every 50 ms for two seconds: an INSERT never sits idle.
		const blockRows = 10
		sent := 0
		var seen []uint64
		start := time.Now()
		for time.Since(start) < 2*time.Second {
			queue <- pool.fill(sent*blockRows, blockRows)
			sent++
			time.Sleep(50 * time.Millisecond)
			if sent%8 == 0 {
				rows, _, _ := tableStats(t, srv)
				seen = append(seen, rows)
			}
		}
		last := seen[len(seen)-1]
		close(queue)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		rows, distinct, _ := tableStats(t, srv)
		if want := uint64(sent * blockRows); rows != want || distinct != want {
			t.Errorf("batch_max_age %s: the table has %d rows, %d distinct; want %d", age, rows, distinct, want)
		}
		if age > 0 {
			// Two seconds in, all but the last age or so of rows are there.
			if min := uint64(sent*blockRows) / 2; last < min {
				t.Errorf("batch_max_age %s: %d of %d rows were in the table while the source ran (seen: %v); want at least %d", age, last, sent*blockRows, seen, min)
			}
			steps := 0
			for i := 1; i < len(seen); i++ {
				if seen[i] > seen[i-1] {
					steps++
				}
			}
			if steps < 2 {
				t.Errorf("batch_max_age %s: the row count grew %d times while the source ran (seen: %v); want an INSERT about every %s", age, steps, seen, age)
			}
		} else if last != 0 {
			t.Errorf("without batch_max_age, %d rows were in the table before the source stopped (seen: %v); the test does not show what batch_max_age changes", last, seen)
		}
	}
}

func TestBatchMaxAgeConfig(t *testing.T) {
	cfg := Config{Enabled: true, Threads: 1, BatchSize: 1, ClickHouse: ClickHouseConfig{Address: "localhost:9000", Database: "d"}}
	cfg.BatchMaxAge = -time.Second
	if err := cfg.Validate(); err == nil {
		t.Error("a negative batch_max_age is accepted")
	}
	cfg.BatchMaxAge = 5 * time.Second
	if err := cfg.Validate(); err != nil {
		t.Errorf("batch_max_age of 5s: %v", err)
	}
}

// An INSERT the server fails is not sent again, since the server may have
// kept part of it. The scheduler says how many failed and how many rows they
// had been given, and every row queued is then in the table or among those.
func TestAFailedInsertIsCounted(t *testing.T) {
	srv := testServer(t)
	exec(t, srv, "ALTER TABLE `"+srv.Database+"`.t ADD CONSTRAINT small CHECK n < 1000000")
	cfg := Config{Enabled: true, Threads: 1, BatchSize: 1, ClickHouse: *srv}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	pool := newTestPool(4)
	queue := make(chan block.SharedColumns, 4)
	s := NewScheduler(quietLog(), &cfg, "t", newTestBlock, pool, queue, metrics.NewDisabledStore())
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	// Ten good blocks, with one the table refuses in their midst.
	const blockRows = 20
	for i := 0; i < 10; i++ {
		if i == 5 {
			queue <- pool.fill(1000000, blockRows)
		}
		queue <- pool.fill(i*blockRows, blockRows)
	}
	close(queue)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the scheduler did not finish")
	}

	inserts, lost := s.Lost()
	if inserts == 0 || lost < blockRows {
		t.Fatalf("Lost() = %d inserts, %d rows; want the refused block of %d rows counted", inserts, lost, blockRows)
	}
	rows, distinct, _ := tableStats(t, srv)
	if rows != distinct {
		t.Errorf("the table has %d rows, %d distinct: a row was written twice", rows, distinct)
	}
	// Every good row is in the table unless it shared an INSERT with the bad
	// block; with one block to an INSERT, none did.
	const want = 10 * blockRows
	if rows+lost < want+blockRows || rows > want {
		t.Errorf("the table has %d rows and %d were counted as lost; want the %d good rows in the table or counted", rows, lost, want)
	}
	if free, size := pool.Stats(); free != size {
		t.Errorf("%d of %d blocks are back in the pool", free, size)
	}
}

// An INSERT the server refuses at once (the table is not there) has already
// been given its first block when the refusal arrives: that block is counted
// as lost, and what is still queued is inserted once the table is there.
func TestAnInsertRefusedAtOnceLosesItsFirstBlock(t *testing.T) {
	srv := testServer(t)
	exec(t, srv, "RENAME TABLE `"+srv.Database+"`.t TO `"+srv.Database+"`.elsewhere")
	cfg := Config{Enabled: true, Threads: 1, BatchSize: 1 << 30, ClickHouse: *srv}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	pool := newTestPool(4)
	queue := make(chan block.SharedColumns, 4)
	s := NewScheduler(quietLog(), &cfg, "t", newTestBlock, pool, queue, metrics.NewDisabledStore())
	done := make(chan error, 1)
	go func() { done <- s.Run(context.Background()) }()

	const blockRows = 20
	for i := 0; i < 3; i++ {
		queue <- pool.fill(i*blockRows, blockRows)
	}
	close(queue)
	// The first INSERT has failed by now, and the worker is waiting to try again.
	time.Sleep(300 * time.Millisecond)
	exec(t, srv, "RENAME TABLE `"+srv.Database+"`.elsewhere TO `"+srv.Database+"`.t")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the scheduler did not finish")
	}
	if inserts, lost := s.Lost(); inserts != 1 || lost != blockRows {
		t.Errorf("Lost() = %d inserts, %d rows; want the one refused INSERT and its first block of %d rows", inserts, lost, blockRows)
	}
	const want = 2 * blockRows
	if rows, distinct, sum := tableStats(t, srv); rows != want || distinct != want || sum != 59*60/2-19*20/2 {
		t.Errorf("the table has %d rows, %d distinct, summing to %d; want rows %d to %d", rows, distinct, sum, blockRows, 3*blockRows-1)
	}
	if free, size := pool.Stats(); free != size {
		t.Errorf("%d of %d blocks are back in the pool", free, size)
	}
}
