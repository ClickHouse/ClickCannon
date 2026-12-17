package otel

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"clickcannon/internal/metrics"
	"clickcannon/internal/otelsim/engine"
	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/plan"
	"clickcannon/internal/otelsim/sink"
)

// A batch the endpoint keeps refusing is given up on after its retries, and
// the scheduler says so: how many batches, and how many rows were in them.
func TestDroppedBatchesAreCounted(t *testing.T) {
	var requests atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer ts.Close()

	out := sink.NewOutput(sink.Logs, sink.Logs.DefaultName(), sink.DefaultLayout(sink.Logs), 4, true)
	var outs [sink.NumTables]*sink.Output
	outs[sink.Logs] = out
	cfg := &Config{Enabled: true, Protocol: protocolHTTP, URL: ts.URL, Threads: 1, BatchSize: 1000, FlushInterval: 10 * time.Millisecond}
	sch := NewScheduler(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, out.Table.Signal(), out.Pool, out.Queue, metrics.NewDisabledStore())
	done := make(chan error, 1)
	go func() { done <- sch.Run(context.Background()) }()

	const rows = 30
	em := &plan.Emitter{Resource: kv.Set{{Key: "service.name", Value: "checkout"}}, Service: "checkout"}
	w := sink.NewWriter(context.Background(), outs, 64)
	base := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC).UnixNano()
	for i := 0; i < rows; i++ {
		w.Log(&engine.LogRecord{Time: base + int64(i)*1e9, Emitter: em, SeverityText: "INFO", SeverityNumber: 9, Body: "line"})
	}
	w.Flush()
	out.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the exporter did not finish")
	}
	batches, lost := sch.Lost()
	if batches == 0 || lost != rows {
		t.Errorf("Lost() = %d batches, %d rows; want all %d rows counted", batches, lost, rows)
	}
	if n := requests.Load(); n < 2 {
		t.Errorf("the endpoint saw %d requests; a refused batch is tried again before it is dropped", n)
	}
}
