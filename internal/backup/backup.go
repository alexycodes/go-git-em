// Package backup runs one backup of one repository: it updates the mirror,
// writes a snapshot if anything changed, and applies retention. It also says
// what that would do (Job.DryRun), and checks the backups an output already
// holds (Job.Check).
package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/alexycodes/go-git-em/internal/bundle"
	"github.com/alexycodes/go-git-em/internal/config"
	"github.com/alexycodes/go-git-em/internal/gitcmd"
	"github.com/alexycodes/go-git-em/internal/mirror"
)

// Layout of an output directory.
const (
	MirrorDir      = "mirror.git"
	SnapshotsDir   = "snapshots"
	LockFile       = ".lock"
	TestRestoreDir = "test-restore.tmp" // a snapshot's test restore, deleted once checked
)

// ErrLocked means another process is backing up or checking the same output.
var ErrLocked = errors.New("another go-git-em is using this output")

// errNoLocks means the output's file system can't lock files.
var errNoLocks = errors.New("files can't be locked here")

// lockOutput is lock, which tests replace to see what happens without locks.
var lockOutput = lock

// staleLock is how old a lock file in the mirror must be for a run to take it
// for a killed git's. A running git holds its locks for moments, but one that
// outlived a kill -9 of go-git-em on Unix may still be at work when the next
// run starts. On Windows, git dies with go-git-em (gitcmd's job object).
var staleLock = func() time.Duration {
	if runtime.GOOS == "windows" {
		return 0
	}
	return time.Minute
}()

// Status says what a successful run did, or what a dry run says it would do.
type Status string

const (
	Created   Status = "created"   // a new snapshot
	Unchanged Status = "unchanged" // the refs match the newest snapshot, which is intact
	Empty     Status = "empty"     // upstream has no refs, so there's nothing to snapshot
)

// Result is what a run did. A run that fails after writing its snapshot still
// reports it.
type Result struct {
	Status   Status
	Snapshot string   // the new snapshot's file name, if Created
	Pruned   []string // the snapshots retention deleted
}

// Job backs up one repository, or checks its backups.
type Job struct {
	Repo config.Repository
	Git  *gitcmd.Runner   // Repo.SSHKey replaces its SSHKey
	Now  func() time.Time // names snapshots; nil means time.Now
	Log  *slog.Logger     // for warnings, and Check's findings; nil discards them
}

// session is what a run, a dry run or a check works with.
type session struct {
	repo    config.Repository
	git     *gitcmd.Runner // with repo's ssh key
	now     func() time.Time
	log     *slog.Logger
	mirror  *mirror.Mirror
	dir     string   // the snapshots' directory
	exclude []string // the prefixes of the refs that snapshots leave out
}

func (j *Job) session() *session {
	git := *j.Git
	git.SSHKey = j.Repo.SSHKey
	now, log := j.Now, j.Log
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &session{
		repo:    j.Repo,
		git:     &git,
		now:     now,
		log:     log,
		mirror:  &mirror.Mirror{Path: filepath.Join(j.Repo.Output, MirrorDir), Git: &git},
		dir:     filepath.Join(j.Repo.Output, SnapshotsDir),
		exclude: excluded(j.Repo),
	}
}

// Run runs one backup within the repository's timeout. A run that fails
// before its snapshot is complete deletes no snapshot, so the older ones keep
// what upstream may have just lost.
func (j *Job) Run(ctx context.Context) (Result, error) {
	ctx, cancel := j.withTimeout(ctx)
	defer cancel()
	s := j.session()

	if err := os.MkdirAll(s.dir, 0o777); err != nil {
		return Result{}, err
	}
	// Another process on this output would remove this run's temporary files,
	// and race it on the mirror and the snapshots.
	unlock, locked, err := s.lock(ctx)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	names, temps, err := scan(s.dir)
	if err != nil {
		return Result{}, err
	}
	// Leftovers take space, and one could block a retry under the same name.
	if err := errors.Join(removeAll(s.dir, temps), os.RemoveAll(s.restoreDir())); err != nil {
		s.log.WarnContext(ctx, "can't remove a temporary file", "err", err)
	}

	// Only the output's lock rules out another go-git-em's git.
	if locked {
		s.removeStaleLocks(ctx)
	}
	if err := s.updateMirror(ctx); err != nil {
		return Result{}, err
	}
	all, err := s.mirror.Fingerprint(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("read the mirror's refs: %w", err)
	}
	refs := without(all, s.exclude)
	if len(refs) == 0 {
		// No retention either: when upstream has lost everything, the
		// snapshots are all that's left of it.
		s.warnEmpty(ctx, all)
		return Result{Status: Empty}, nil
	}

	same, err := s.newestHolds(ctx, names, refs)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: Unchanged}
	if !same {
		name, err := s.snapshot(ctx, names, refs)
		if name == "" {
			return Result{}, err
		}
		res = Result{Status: Created, Snapshot: name}
		if err != nil {
			return res, err
		}
		names = append(names, name)
		s.warnLFS(ctx)
	}

	// Unchanged runs apply retention too, so that a lower retention takes
	// effect without waiting for an upstream change.
	var pruneErr error
	res.Pruned, pruneErr = prune(s.dir, names, s.repo.Retention)
	// The snapshot is safe by now, so a failed gc is only worth a warning.
	if err := s.mirror.Housekeep(ctx); err != nil {
		s.log.WarnContext(ctx, "git gc failed", "err", err)
	}
	if pruneErr != nil {
		return res, fmt.Errorf("retention: %w", pruneErr)
	}
	return res, nil
}

// restoreDir is where a snapshot's test restore goes.
func (s *session) restoreDir() string { return filepath.Join(s.repo.Output, TestRestoreDir) }

// removeStaleLocks removes the lock files that make every later run fail. A
// git killed in its work, by the wait delay or as Git for Windows is by a stop,
// leaves them. No other process may be using the mirror.
func (s *session) removeStaleLocks(ctx context.Context) {
	removed, err := s.mirror.RemoveStaleLocks(time.Now().Add(-staleLock))
	if len(removed) > 0 {
		// A fetch killed while it updates many refs leaves a lock for each.
		s.log.WarnContext(ctx, "removed lock files that a killed git left in the mirror", "count", len(removed), "files", strings.Join(removed[:min(len(removed), 5)], " "))
	}
	if err != nil {
		s.log.WarnContext(ctx, "can't remove lock files that git left in the mirror", "err", err)
	}
}

// updateMirror brings the mirror up to date with upstream, or clones it.
func (s *session) updateMirror(ctx context.Context) error {
	cloned, oldURL, err := s.mirror.Sync(ctx, s.repo.Input)
	if oldURL != "" { // even if the fetch then failed: the mirror now has the new URL
		s.log.WarnContext(ctx, "the input changed: the mirror now fetches from it", "was", config.Redact(oldURL))
	}
	if err != nil {
		return fmt.Errorf("update the mirror: %w", err)
	}
	// A fresh clone already has upstream's default branch. Otherwise, HEAD only
	// has to catch up eventually: the next run can do it.
	if !cloned {
		if err := s.mirror.FollowHead(ctx); err != nil {
			s.log.WarnContext(ctx, "can't read upstream's default branch", "err", err)
		}
	}
	return nil
}

// warnLFS warns if the repository uses Git LFS, whose files aren't backed up.
func (s *session) warnLFS(ctx context.Context) {
	switch lfs, err := s.mirror.UsesLFS(ctx); {
	case err != nil:
		s.log.WarnContext(ctx, "can't tell whether the repository uses Git LFS", "err", err)
	case lfs:
		s.log.WarnContext(ctx, "the repository uses Git LFS: the snapshot holds only the LFS pointer files, not their content")
	}
}

// reviewRefs are the prefixes of the forges' review refs: pull requests on
// GitHub, Gitea and Forgejo, GitLab's merge requests and Bitbucket Data
// Center's pull requests. They change far more often than the branches, and
// forges refuse pushes to them, so snapshots leave them out unless
// pull_requests is true. The mirror keeps them, so changing the setting takes
// effect at the next run, with nothing to fetch again.
var reviewRefs = []string{"refs/pull/", "refs/merge-requests/", "refs/pull-requests/"}

// excluded returns the prefixes of the refs that repo's snapshots leave out.
// The fingerprint and git bundle create must leave out the same refs, or the
// check that the snapshot holds the fingerprint fails.
func excluded(repo config.Repository) []string {
	if repo.PullRequests {
		return nil
	}
	return reviewRefs
}

// without returns the fingerprint refs, "objectname refname" lines, but those
// whose names start with one of the exclude prefixes. HEAD stays, as in the
// bundle, even if it points at an excluded ref.
func without(refs, exclude []string) []string {
	return slices.DeleteFunc(slices.Clone(refs), func(line string) bool {
		_, name, _ := strings.Cut(line, " ")
		return slices.ContainsFunc(exclude, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
	})
}

// warnEmpty warns that there's nothing to snapshot, given all of upstream's
// refs: none, or only those that snapshots leave out.
func (s *session) warnEmpty(ctx context.Context, all []string) {
	if len(all) == 0 {
		s.log.WarnContext(ctx, "upstream has no refs: no snapshot")
	} else {
		s.log.WarnContext(ctx, "upstream has only pull request refs, and pull_requests is false: no snapshot")
	}
}

// withTimeout returns ctx under the repository's timeout, if it has one.
func (j *Job) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if j.Repo.Timeout > 0 {
		return context.WithTimeout(ctx, j.Repo.Timeout)
	}
	return ctx, func() {}
}

// lock locks the output, which must exist, until unlock. locked is false
// where files can't be locked, which lock warns about, and a run then goes on
// unlocked.
func (s *session) lock(ctx context.Context) (unlock func(), locked bool, err error) {
	switch unlock, err := lockOutput(filepath.Join(s.repo.Output, LockFile)); {
	case err == nil:
		return unlock, CanLock, nil
	case errors.Is(err, errNoLocks):
		s.log.WarnContext(ctx, "can't lock the output: two go-git-em processes could use it at once", "err", err)
		return func() {}, false, nil
	default:
		return nil, false, fmt.Errorf("lock the output: %w", err)
	}
}

// newestHolds reports whether the newest of the snapshots names, if any, holds
// exactly refs, intact. One whose refs can't be read, or that is damaged,
// doesn't, so a new one is due. The error is ctx's.
func (s *session) newestHolds(ctx context.Context, names, refs []string) (bool, error) {
	if len(names) == 0 {
		return false, nil
	}
	newest := names[len(names)-1]
	path := filepath.Join(s.dir, newest)
	stopped := func() error { return fmt.Errorf("check the newest snapshot: %w", ctx.Err()) }
	heads, err := bundle.Heads(ctx, s.git, s.mirror.Path, path)
	if ctx.Err() != nil {
		return false, stopped() // not the snapshot's fault
	}
	if err != nil {
		s.log.WarnContext(ctx, "can't read the newest snapshot's refs: a new one is due", "snapshot", newest, "err", err)
		return false, nil
	}
	if !slices.Equal(heads, refs) {
		return false, nil
	}
	// Heads reads only the header. Damage since the snapshot was written
	// would go unnoticed for as long as upstream doesn't change.
	err = bundle.CheckFile(ctx, path)
	if ctx.Err() != nil {
		return false, stopped()
	}
	if err != nil {
		s.log.WarnContext(ctx, "the newest snapshot is damaged: a new one is due", "snapshot", newest, "err", err)
		return false, nil
	}
	return true, nil
}

// snapshot writes a snapshot of the mirror, next to the snapshots names, and
// returns its file name. The snapshot must hold exactly refs: the mirror's, but
// those that snapshots leave out. It writes to a temporary file first, so that
// only a complete snapshot that passed its checks gets a snapshot's name. Once
// the snapshot has its name, snapshot returns it, even with an error.
func (s *session) snapshot(ctx context.Context, names, refs []string) (string, error) {
	name, err := s.newName(ctx, names)
	if err != nil {
		return "", err
	}
	path := filepath.Join(s.dir, name)
	// os.Rename replaces an existing file. Only another process using the
	// same output could race this check, where the output's lock can't keep it
	// out.
	if _, err := os.Lstat(path); err == nil {
		return "", fmt.Errorf("snapshot %s already exists", name)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	tmp := filepath.Join(s.dir, "."+name+".tmp")
	err = s.writeSnapshot(ctx, tmp, refs)
	if err == nil && s.repo.TestRestore {
		err = s.testRestore(ctx, tmp)
	}
	if err != nil {
		err = s.blameMirror(ctx, err)
	} else {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp) // the next run would remove it anyway
		return "", err
	}
	// Retention deletes older snapshots next: the new one must survive a crash.
	if err := syncDir(s.dir); err != nil && !unsupported(err) {
		return name, fmt.Errorf("flush %s: %w", s.dir, err)
	}
	return name, nil
}

// newName returns a new snapshot's file name, for the current time. Retention
// keeps the latest names, so it must sort after those in names even if the
// clock went back, or a snapshot was named in the future.
func (s *session) newName(ctx context.Context, names []string) (string, error) {
	name := snapshotName(s.now())
	if len(names) == 0 || name > names[len(names)-1] {
		return name, nil
	}
	newest := names[len(names)-1]
	t, err := time.Parse(nameLayout, strings.TrimSuffix(newest, ".bundle"))
	if err != nil {
		return "", err
	}
	name = snapshotName(t.Add(time.Millisecond))
	if !isSnapshot(name) {
		return "", fmt.Errorf("can't name a snapshot after %s", newest)
	}
	s.log.WarnContext(ctx, "the clock is behind the newest snapshot: naming this one just after it", "newest", newest, "snapshot", name)
	return name, nil
}

// writeSnapshot writes a snapshot to path, and checks it.
func (s *session) writeSnapshot(ctx context.Context, path string, refs []string) error {
	repo := s.mirror.Path
	if err := bundle.Create(ctx, s.git, repo, path, s.exclude); err != nil {
		return fmt.Errorf("create the snapshot: %w", err)
	}
	if err := syncFile(path); err != nil {
		return err
	}
	if err := bundle.Verify(ctx, s.git, repo, path); err != nil {
		return fmt.Errorf("verify the snapshot: %w", err)
	}
	heads, err := bundle.Heads(ctx, s.git, repo, path)
	if err != nil {
		return fmt.Errorf("read the snapshot's refs: %w", err)
	}
	if !slices.Equal(heads, refs) {
		return errors.New("the snapshot's refs differ from the mirror's")
	}
	return nil
}

// testRestore restores the snapshot at path, then deletes what it restored.
// writeSnapshot's checks read the pack's bytes, not its objects, and git
// copies the mirror's objects into a bundle without checking them: damage in
// the mirror would pass.
func (s *session) testRestore(ctx context.Context, path string) error {
	dir := s.restoreDir()
	err := bundle.Restore(ctx, s.git, path, dir)
	if rmErr := os.RemoveAll(dir); rmErr != nil { // else the next run removes it
		s.log.WarnContext(ctx, "can't remove the test restore", "err", rmErr)
	}
	if err != nil {
		return fmt.Errorf("test restore: %w", err)
	}
	return nil
}

// blameMirror checks the mirror's objects after git failed to write or check
// a snapshot with err, and adds to err that the mirror is damaged if they
// are. Damage there spoils every new snapshot until the mirror is cloned
// again, and git's errors don't say where the damage is.
func (s *session) blameMirror(ctx context.Context, err error) error {
	if ctx.Err() != nil || gitcmd.ExitCode(err) <= 0 {
		return err // the mirror's data can't have caused it
	}
	// Other failures, such as a pack directory that can't be read, are no
	// reason to delete the mirror.
	if verifyErr := s.mirror.Verify(ctx); mirrorDamaged(verifyErr) && ctx.Err() == nil {
		return fmt.Errorf("%w; the mirror is damaged: delete %s, and the next run clones it again: %w", err, s.mirror.Path, verifyErr)
	}
	return err
}

// syncFile flushes a file to disk. On Windows, that needs the file open for
// writing.
func syncFile(path string) error {
	if runtime.GOOS == "windows" {
		return syncPath(path, os.O_RDWR)
	}
	return syncPath(path, os.O_RDONLY)
}

// syncDir flushes a directory's entries to disk, such as a file just renamed
// into it. Windows can't: a directory can't be opened for writing there.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	return syncPath(dir, os.O_RDONLY)
}

func syncPath(path string, flag int) error {
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// unsupported reports whether err says the file system can't flush a
// directory or lock a file, as some network and FUSE file systems can't.
func unsupported(err error) bool {
	return errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL)
}

// scan returns the snapshots in dir, oldest first, and the temporary files
// that interrupted runs left there.
func scan(dir string) (snapshots, temps []string, err error) {
	entries, err := os.ReadDir(dir) // sorted by name, which is time order
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		switch {
		case isSnapshot(e.Name()):
			snapshots = append(snapshots, e.Name())
		case isTemp(e.Name()):
			temps = append(temps, e.Name())
		}
	}
	return snapshots, temps, nil
}

// removeAll removes the named files from dir.
func removeAll(dir string, names []string) error {
	var errs []error
	for _, name := range names {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// prune deletes the snapshots beyond the keep latest, and returns those it
// deleted.
func prune(dir string, snapshots []string, keep int) ([]string, error) {
	var pruned []string
	var errs []error
	for _, name := range toDelete(snapshots, keep) {
		switch err := os.Remove(filepath.Join(dir, name)); {
		case err == nil:
			pruned = append(pruned, name)
		case !errors.Is(err, fs.ErrNotExist): // already gone isn't this run's doing
			errs = append(errs, err)
		}
	}
	return pruned, errors.Join(errs...)
}
