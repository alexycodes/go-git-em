package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/alexycodes/go-git-em/internal/backup"
	"github.com/alexycodes/go-git-em/internal/config"
)

// Each repository has its line, after one for each snapshot its backup would
// delete, and the summary counts the failures.
func TestRunDryRunLogLines(t *testing.T) {
	results := map[string]struct {
		res backup.DryRunResult
		err error
	}{
		"/backups/0": {res: backup.DryRunResult{Status: backup.WouldCreate, WouldPrune: []string{"a.bundle", "b.bundle"}}},
		"/backups/1": {res: backup.DryRunResult{Status: backup.Unchanged}},
		"/backups/2": {res: backup.DryRunResult{Status: backup.Empty}},
		"/backups/3": {err: errors.New("git ls-remote: exit status 128")},
		// A repository's own timeout is a failure, though it's a context error too.
		"/backups/4": {err: fmt.Errorf("list upstream's refs: %w", context.DeadlineExceeded)},
	}
	var logs bytes.Buffer
	code := runDryRun(t.Context(), newLogger(&logs, slog.LevelInfo, "text", nil), repos(5), 1, func(ctx context.Context, repo config.Repository, log *slog.Logger) (backup.DryRunResult, error) {
		log.WarnContext(ctx, "from the job")
		r := results[repo.Output]
		return r.res, r.err
	})
	if code != exitFail {
		t.Errorf("exit code %d, want %d", code, exitFail)
	}
	rest := logs.String()
	for _, want := range []string{ // in this order
		`level=WARN msg="dry run: nothing is backed up or deleted"` + "\n",
		`level=WARN msg="from the job" output=/backups/0 input=https://example.com/0.git`,
		`level=INFO msg="would delete a snapshot" output=/backups/0 input=https://example.com/0.git snapshot=a.bundle`,
		`level=INFO msg="would delete a snapshot" output=/backups/0 input=https://example.com/0.git snapshot=b.bundle`,
		`level=INFO msg="dry run" output=/backups/0 input=https://example.com/0.git result=would_create would_prune=2 duration=`,
		`level=INFO msg="dry run" output=/backups/1 input=https://example.com/1.git result=unchanged would_prune=0 duration=`,
		`level=INFO msg="dry run" output=/backups/2 input=https://example.com/2.git result=empty would_prune=0 duration=`,
		`level=ERROR msg="dry run" output=/backups/3 input=https://example.com/3.git result=failed would_prune=0 duration=`,
		`err="git ls-remote: exit status 128"`,
		`level=ERROR msg="dry run" output=/backups/4 input=https://example.com/4.git result=failed would_prune=0 duration=`,
		`level=ERROR msg="some dry runs failed" failed=2 repositories=5`,
	} {
		_, after, ok := strings.Cut(rest, want)
		if !ok {
			t.Fatalf("logs lack %q, or have it too early:\n%s", want, logs.String())
		}
		rest = after
	}
	checkErrs(t, logs.String())
	// Whatever counts backups in the logs mustn't count dry runs.
	if strings.Contains(logs.String(), "msg=backup") {
		t.Errorf("a dry run logged a backup:\n%s", logs.String())
	}
}

// Without a failure, whatever is due, a dry run exits 0.
func TestRunDryRunSucceeds(t *testing.T) {
	var logs bytes.Buffer
	code := runDryRun(t.Context(), newLogger(&logs, slog.LevelInfo, "text", nil), repos(2), 2, func(context.Context, config.Repository, *slog.Logger) (backup.DryRunResult, error) {
		return backup.DryRunResult{Status: backup.WouldCreate}, nil
	})
	if code != exitOK || strings.Contains(logs.String(), "level=ERROR") || strings.Contains(logs.String(), "err=") {
		t.Errorf("exit code %d, logs:\n%s", code, logs.String())
	}
}

// A dry run that a signal cut short, and those it kept from starting, are
// unfinished.
func TestRunDryRunInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var logs bytes.Buffer
	code := runDryRun(ctx, newLogger(&logs, slog.LevelDebug, "text", nil), repos(3), 1, func(ctx context.Context, _ config.Repository, _ *slog.Logger) (backup.DryRunResult, error) {
		cancel()
		return backup.DryRunResult{}, ctx.Err()
	})
	if code != exitFail {
		t.Errorf("exit code %d, want %d", code, exitFail)
	}
	for _, want := range []string{
		`level=WARN msg="dry run" output=/backups/0 input=https://example.com/0.git result=interrupted would_prune=0 duration=`,
		`err="context canceled"`,
		`level=DEBUG msg="dry run" output=/backups/1 input=https://example.com/1.git result=skipped reason=interrupted`,
		`level=DEBUG msg="dry run" output=/backups/2 input=https://example.com/2.git result=skipped reason=interrupted`,
		`level=ERROR msg=interrupted unfinished=3 repositories=3`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %q:\n%s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "failed") {
		t.Errorf("an interrupted dry run counts as failed:\n%s", logs.String())
	}
}
