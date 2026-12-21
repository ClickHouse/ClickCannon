package generate

import (
	"context"
	"fmt"
	"log/slog"

	"clickcannon/internal/block"
	"clickcannon/internal/metrics"

	"golang.org/x/time/rate"
)

// worker generates synthetic data blocks and pushes them to the insert queue.
type worker struct {
	id          int
	idStr       string
	log         *slog.Logger
	rng         *Rng
	blockRng    *Rng
	blockPool   block.Pool
	insertQueue chan<- block.SharedColumns
	metrics     metrics.Store
	limiter     *rate.Limiter // nil if unlimited
	cfg         *Config
	dataType    string
	passthrough bool // when true, blocks are released immediately (benchmarks generation throughput)

	logsFiller     *LogsFiller
	tracesFiller   *TracesFiller
	profilesFiller *ProfilesFiller
}

func (w *worker) ID() int { return w.id }

func (w *worker) Run(ctx context.Context) error {
	w.log.Info("started", "worker_id", w.id)
	defer w.log.Info("stopped", "worker_id", w.id)

	for {
		// Check context at the top of every iteration.
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		rowsPerBlock := w.cfg.SampleRowsPerBlock(w.blockRng)

		// Rate limit: wait for permission to generate a block
		if w.limiter != nil {
			if err := w.limiter.WaitN(ctx, rowsPerBlock); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("rate limiter wait: %w", err)
			}
		}

		cols := w.blockPool.Acquire()
		cols.Reset()

		var rowsFilled int
		switch w.dataType {
		case "logs":
			logCols, ok := cols.(*GenLogsColumns)
			if !ok {
				w.blockPool.Release(cols)
				return fmt.Errorf("expected *GenLogsColumns, got %T", cols)
			}
			rowsFilled = w.logsFiller.Fill(ctx, w.rng, logCols, rowsPerBlock)
		case "traces":
			traceCols, ok := cols.(*GenTracesColumns)
			if !ok {
				w.blockPool.Release(cols)
				return fmt.Errorf("expected *GenTracesColumns, got %T", cols)
			}
			rowsFilled = w.tracesFiller.Fill(ctx, w.rng, traceCols, rowsPerBlock)
		case "profiles":
			profileCols, ok := cols.(*GenProfilesColumns)
			if !ok {
				w.blockPool.Release(cols)
				return fmt.Errorf("expected *GenProfilesColumns, got %T", cols)
			}
			rowsFilled = w.profilesFiller.Fill(ctx, w.rng, profileCols, rowsPerBlock)
		}

		// Partial fill from cancellation — discard the block
		if rowsFilled < rowsPerBlock {
			w.blockPool.Release(cols)
			return nil
		}

		w.metrics.IncrementMetric(metrics.GenerateRowsTotal, uint64(rowsPerBlock))
		w.metrics.IncrementMetric(metrics.GenerateBlocksTotal, 1)
		w.metrics.IncrementMetricWithAttr(metrics.GenerateRowsWorkerTotal, uint64(rowsPerBlock), "worker_id", w.idStr)

		if w.passthrough {
			w.blockPool.Release(cols)
			continue
		}

		select {
		case <-ctx.Done():
			w.blockPool.Release(cols)
			return nil
		case w.insertQueue <- cols:
		}
	}
}
