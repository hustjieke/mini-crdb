package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hustjieke/mini-crdb/pkg/server"
	"github.com/spf13/cobra"
)

func newStartCmd() *cobra.Command {
	cfg := server.DefaultConfig()
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start the mini-crdb server",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStart(cmd.Context(), cfg)
		},
	}
	f := cmd.Flags()
	f.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "data directory")
	f.StringVar(&cfg.ListenAddr, "listen-addr", cfg.ListenAddr, "SQL listen address")
	f.StringVar(&cfg.HTTPAddr, "http-addr", cfg.HTTPAddr, "debug http address (/debug/pprof, /debug/vars)")
	f.Int64Var(&cfg.MemtableSize, "memtable-size", cfg.MemtableSize, "memtable flush threshold in bytes")
	f.IntVar(&cfg.L0CompactionThreshold, "l0-compaction-threshold", cfg.L0CompactionThreshold, "number of L0 SSTables that triggers compaction")
	f.DurationVar(&cfg.CompactCheckInterval, "compact-check-interval", cfg.CompactCheckInterval, "periodic compaction check interval")
	f.DurationVar(&cfg.GCTTL, "gc-ttl", cfg.GCTTL, "MVCC version retention window")
	f.DurationVar(&cfg.LockWaitTimeout, "lock-wait-timeout", cfg.LockWaitTimeout, "lock wait timeout (Step B)")
	f.BoolVar(&cfg.StrictClock, "strict-clock", cfg.StrictClock, "refuse to start on clock rewind beyond threshold")
	f.Int64Var(&cfg.VecMemLimit, "vec-mem-limit", cfg.VecMemLimit, "vectorized hash aggregation memory limit in bytes")
	f.StringVar(&cfg.LogLevel, "log-level", cfg.LogLevel, "log level (debug/info/warn/error)")
	return cmd
}

func runStart(ctx context.Context, cfg server.Config) error {
	level := new(slog.LevelVar)
	if err := level.UnmarshalText([]byte(cfg.LogLevel)); err != nil {
		return fmt.Errorf("invalid --log-level: %w", err)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	s := server.New(cfg)
	if err := s.Start(); err != nil {
		return err
	}
	slog.Info("mini-crdb started",
		"version", Version, "commit", GitCommit,
		"dataDir", cfg.DataDir, "listenAddr", cfg.ListenAddr, "httpAddr", cfg.HTTPAddr)

	<-ctx.Done()
	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.Stop(shutdownCtx)
}
