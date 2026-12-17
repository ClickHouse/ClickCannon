package insert

import (
	"clickcannon/internal/block"
	"clickcannon/internal/metrics"
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

type Scheduler struct {
	log             *slog.Logger
	workerLog       *slog.Logger
	insertCfg       *Config
	nb              *nodeBalancer
	blockCreateFunc func() block.SharedColumns
	blockPool       block.Pool
	queue           <-chan block.SharedColumns
	metrics         metrics.Store
	insertTable     string

	lostInserts atomic.Uint64
	lostRows    atomic.Uint64
}

// Lost returns how many INSERTs failed after they had been given rows, and
// how many rows those INSERTs had been given. A failed INSERT is not sent
// again, because the server may have kept part of it: of those rows, some or
// all are missing from the table.
func (s *Scheduler) Lost() (inserts, rows uint64) {
	return s.lostInserts.Load(), s.lostRows.Load()
}

func NewScheduler(
	log *slog.Logger,
	insertCfg *Config,
	insertTable string,
	blockCreateFunc func() block.SharedColumns,
	blockPool block.Pool,
	queue <-chan block.SharedColumns,
	metrics metrics.Store,
) *Scheduler {
	return &Scheduler{
		log:             log.With("component", "insert_scheduler"),
		workerLog:       log,
		insertCfg:       insertCfg,
		blockCreateFunc: blockCreateFunc,
		blockPool:       blockPool,
		queue:           queue,
		metrics:         metrics,
		insertTable:     insertTable,
	}
}

func (s *Scheduler) Run(ctx context.Context) error {
	s.log.Info("started")

	var wg sync.WaitGroup

	if s.insertCfg.BalanceNodes {
		s.nb = newNodeBalancer(s.workerLog, &s.insertCfg.ClickHouse)
		err := s.nb.FetchNodes()
		if err != nil {
			s.log.Error("failed to fetch nodes for node balancer", "err", err)
		}
	}

	for i := range s.insertCfg.Threads {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			s.metrics.IncrementMetric(metrics.ActiveInserters, 1)
			s.runWorker(ctx, id)
			s.metrics.DecrementMetric(metrics.ActiveInserters, 1)
		}(i)
	}

	wg.Wait()
	s.log.Info("stopped")

	return nil
}

func (s *Scheduler) runWorker(ctx context.Context, id int) {
	const (
		baseBackoff = 500 * time.Millisecond
		maxBackoff  = 30 * time.Second
	)
	backoff := baseBackoff

	// first is a block received while checking whether the queue was closed. It is handed to the next
	// worker, so that a block arriving at that moment is inserted rather than dropped.
	var first block.SharedColumns
	defer func() {
		if first != nil {
			s.blockPool.Release(first)
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		if first == nil && len(s.queue) == 0 {
			select {
			case blk, ok := <-s.queue:
				if !ok {
					return
				}
				first = blk
			default:
			}
		}

		w := newWorker(id, s.workerLog, s.insertCfg, s.nb, s.blockCreateFunc, s.blockPool, s.insertTable, s.queue, s.metrics)
		w.first = first
		err := w.Run(ctx)
		// A worker that failed before it started sending still holds the block.
		first = w.first
		if w.lostRows > 0 {
			s.lostInserts.Add(1)
			s.lostRows.Add(uint64(w.lostRows))
		}

		switch {
		case err == nil:
			return
		case errors.Is(err, context.Canceled):
			return
		case errors.Is(err, errWorkerRetired):
			backoff = baseBackoff
		default:
			s.log.Warn("insert worker failed, restarting", "worker_id", id, "err", err, "backoff", backoff, "rows_not_confirmed", w.lostRows)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}
}
