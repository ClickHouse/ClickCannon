package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"clickcannon/internal/app"
	"clickcannon/internal/metricgen"
	"clickcannon/internal/metrics"
	"clickcannon/internal/otelsim"
	"clickcannon/internal/user"
)

// runOTelSim runs ClickCannon as an OpenTelemetry simulator: otelsim
// generates the metrics, logs and traces of a simulated system and sends
// them through the configured sink, the native ClickHouse inserts or the OTLP
// exporter. The metric_gen and user modes run beside it as usual.
//
// The first interrupt stops generation and lets the sink send what has been
// generated; a second one stops at once.
func runOTelSim(runID, runName string, cfg *app.Config, log *slog.Logger) {
	terminate := make(chan os.Signal, 2)
	signal.Notify(terminate, os.Interrupt, syscall.SIGTERM)

	genCtx, stopGen := context.WithCancel(context.Background())
	defer stopGen()
	hardCtx, stopAll := context.WithCancel(context.Background())
	defer stopAll()
	finished := make(chan struct{})
	go func() {
		select {
		case <-terminate:
		case <-finished:
			return
		}
		log.Info("stop requested: sending what has been generated (interrupt again to stop at once)")
		stopGen()
		select {
		case <-terminate:
			log.Warn("stopping at once")
			stopAll()
		case <-finished:
		}
	}()
	defer close(finished)

	opts := otelsim.Options{Config: cfg.OTelSim, Seed: cfg.App.Seed}
	if cfg.Insert.Enabled {
		opts.Insert = &cfg.Insert
	}
	if cfg.OTel.Enabled {
		opts.OTel = &cfg.OTel
	}
	sim, err := otelsim.New(genCtx, log, opts)
	if err != nil {
		log.Error("otelsim: cannot start", "err", err)
		os.Exit(1)
	}

	metricsCtx, cancelMetrics := context.WithCancel(context.Background())
	var metricsWg sync.WaitGroup
	var metricsStore metrics.Store = metrics.NewDisabledStore()
	if cfg.Metrics.Enabled {
		runAttr := cfg.Metrics.Attributes
		if runAttr == nil {
			runAttr = make(map[string]string)
		}
		m, metricsErr := metrics.NewWorker(log, runID, runName, "otelsim", 0, 0, runAttr, &cfg.Metrics, sim.Pools(), nil)
		if metricsErr != nil {
			log.Error("failed to create metrics worker", "err", metricsErr)
			os.Exit(1)
		}
		metricsStore = m
		metricsWg.Go(func() {
			if mErr := m.Run(metricsCtx); mErr != nil && !errors.Is(mErr, context.Canceled) {
				log.Error("metrics worker error", "err", mErr)
			}
		})
	}

	var sideWg sync.WaitGroup
	sideCtx, cancelSide := context.WithCancel(context.Background())
	if cfg.MetricGen.Enabled {
		mgs := metricgen.NewScheduler(log, &cfg.MetricGen, cfg.App.Seed, metricsStore)
		sideWg.Go(func() {
			if mgsErr := mgs.Run(sideCtx); mgsErr != nil && !errors.Is(mgsErr, context.Canceled) {
				log.Error("metric generator scheduler error", "err", mgsErr)
			}
		})
	}
	if cfg.User.Enabled {
		uws := user.NewScheduler(log, cfg.App.Seed, &cfg.User, metricsStore)
		sideWg.Go(func() {
			if uwsErr := uws.Run(sideCtx); uwsErr != nil && !errors.Is(uwsErr, context.Canceled) {
				log.Error("user worker scheduler error", "err", uwsErr)
			}
		})
	}

	runErr := sim.Run(genCtx, hardCtx, metricsStore)
	if runErr != nil {
		log.Error("otelsim error", "err", runErr)
	}

	cancelSide()
	sideWg.Wait()
	cancelMetrics()
	metricsWg.Wait()

	log.Info("done")
	if runErr != nil {
		os.Exit(1)
	}
}
