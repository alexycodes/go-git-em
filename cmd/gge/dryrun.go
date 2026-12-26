package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/alexycodes/go-git-em/internal/backup"
	"github.com/alexycodes/go-git-em/internal/config"
)

// dryRunFunc says what a backup of repo would do, logging its warnings to log.
type dryRunFunc func(ctx context.Context, repo config.Repository, log *slog.Logger) (backup.DryRunResult, error)

// runDryRun says what runOnce would do, in the same order and with the same
// limit. It logs one line per repository and a summary of any failures, and
// returns exitFail if any dry run failed or was interrupted. It never pings: a
// ping says that a backup ran.
func runDryRun(ctx context.Context, logger *slog.Logger, repos []config.Repository, parallel int, dryRun dryRunFunc) int {
	// A GGE_DRY_RUN left set would otherwise stop every backup unnoticed.
	logger.WarnContext(ctx, "dry run: nothing is backed up or deleted")
	count := forEach(repos, parallel, func(repo config.Repository) outcome {
		return dryRunOne(ctx, repoLogger(logger, repo), repo, dryRun)
	})
	if n := count[interrupted]; n > 0 {
		logger.ErrorContext(ctx, "interrupted", "unfinished", n, "repositories", len(repos))
	}
	if n := count[failed]; n > 0 {
		logger.ErrorContext(ctx, "some dry runs failed", "failed", n, "repositories", len(repos))
	}
	if count[succeeded] < int64(len(repos)) {
		return exitFail
	}
	return exitOK
}

// dryRunOne runs one dry run and logs its result to log, a repoLogger, after
// the snapshots the backup would delete. No line says msg=backup, or whatever
// counts backups in the logs would count it.
func dryRunOne(ctx context.Context, log *slog.Logger, repo config.Repository, dryRun dryRunFunc) outcome {
	if ctx.Err() != nil {
		log.DebugContext(ctx, "dry run", "result", "skipped", "reason", "interrupted")
		return interrupted
	}

	start := time.Now()
	res, err := dryRun(ctx, repo, log)
	o, level, result := succeeded, slog.LevelInfo, string(res.Status)
	switch {
	case stoppedBySignal(ctx, err):
		o, level, result = interrupted, slog.LevelWarn, "interrupted"
	case err != nil:
		o, level, result = failed, slog.LevelError, "failed"
	}
	for _, name := range res.WouldPrune {
		log.InfoContext(ctx, "would delete a snapshot", "snapshot", name)
	}
	attrs := []any{"result", result, "would_prune", len(res.WouldPrune), "duration", time.Since(start).Round(time.Millisecond)}
	if err != nil {
		attrs = append(attrs, "err", err)
	}
	log.Log(ctx, level, "dry run", attrs...)
	return o
}
