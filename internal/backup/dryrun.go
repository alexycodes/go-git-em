package backup

import (
	"context"
	"errors"
	"io/fs"

	"github.com/alexycodes/go-git-em/internal/config"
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
	s := j.session()

	all, oldURL, err := s.mirror.Upstream(ctx, s.repo.Input)
	if oldURL != "" { // even if upstream can't be read, as for Run
		s.log.WarnContext(ctx, "the input changed: a backup would point the mirror at it", "was", config.Redact(oldURL))
	}
	if err != nil {
		return DryRunResult{}, err
	}
	refs := without(all, s.exclude)
	if len(refs) == 0 {
		s.warnEmpty(ctx, all)
		return DryRunResult{Status: Empty}, nil
	}

	names, _, err := scan(s.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return DryRunResult{}, err
	}
	same, err := s.newestHolds(ctx, names, refs)
	if err != nil {
		return DryRunResult{}, err
	}
	res := DryRunResult{Status: Unchanged}
	if !same {
		res.Status = WouldCreate
		names = append(names, "new") // sorts last, as the new snapshot's name would
	}
	res.WouldPrune = toDelete(names, s.repo.Retention)
	return res, nil
}
