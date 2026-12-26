package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/alexycodes/go-git-em/internal/config"
	"github.com/alexycodes/go-git-em/internal/mirror"
)

// WouldCreate is the Status of a dry run where Run's would be Created.
const WouldCreate Status = "would_create"

// DryRunResult is what a run would do.
type DryRunResult struct {
	Status     Status   // WouldCreate, Unchanged or Empty
	WouldPrune []string // the snapshots retention would delete
}

// DryRun says what Run would do now, within the repository's timeout. It
// downloads and changes nothing. It doesn't lock the output, or a scheduled run
// could find it locked and be skipped, so a run at the same time can make its
// answer out of date.
func (j *Job) DryRun(ctx context.Context) (DryRunResult, error) {
	ctx, cancel := j.withTimeout(ctx)
	defer cancel()
	git := *j.Git
	git.SSHKey = j.Repo.SSHKey
	log := j.logger()

	m := &mirror.Mirror{Path: filepath.Join(j.Repo.Output, MirrorDir), Git: &git}
	all, oldURL, err := m.Upstream(ctx, j.Repo.Input)
	if oldURL != "" { // even if upstream can't be read, as for Run
		log.WarnContext(ctx, "the input changed: a backup would point the mirror at it", "was", config.Redact(oldURL))
	}
	if err != nil {
		return DryRunResult{}, err
	}
	refs := without(all, j.excluded())
	if len(refs) == 0 {
		warnEmpty(ctx, log, all)
		return DryRunResult{Status: Empty}, nil
	}

	dir := filepath.Join(j.Repo.Output, SnapshotsDir)
	names, _, err := scan(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return DryRunResult{}, err
	}
	same := false
	if len(names) > 0 {
		if same, err = matches(ctx, &git, log, m.Path, filepath.Join(dir, names[len(names)-1]), refs); err != nil {
			return DryRunResult{}, fmt.Errorf("check the newest snapshot: %w", err)
		}
	}
	res := DryRunResult{Status: Unchanged}
	if !same {
		res.Status = WouldCreate
		names = append(names, "new") // sorts last, as the new snapshot's name would
	}
	res.WouldPrune = toDelete(names, j.Repo.Retention)
	return res, nil
}
