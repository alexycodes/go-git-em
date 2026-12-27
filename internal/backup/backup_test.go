package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexycodes/go-git-em/internal/config"
	"github.com/alexycodes/go-git-em/internal/gitcmd"
	"github.com/alexycodes/go-git-em/internal/gittest"
)

// env is a fixture repository, and a Job that backs it up.
type env struct {
	git *gitcmd.Runner
	src string
	job *Job
	log *bytes.Buffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	git := gittest.Runner(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	gittest.Fixture(t, git, src)
	var log bytes.Buffer
	now := time.Date(2026, 11, 1, 23, 0, 0, 0, time.UTC)
	return &env{git: git, src: src, log: &log, job: &Job{
		Repo: config.Repository{Input: src, Output: filepath.Join(dir, "out"), Timeout: time.Minute, TestRestore: true},
		Git:  git,
		Now:  func() time.Time { now = now.Add(time.Second); return now },
		Log:  slog.New(slog.NewTextHandler(&log, nil)),
	}}
}

func (e *env) run(t *testing.T, want Status) Result {
	t.Helper()
	res, err := e.job.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != want {
		t.Fatalf("status = %s, want %s", res.Status, want)
	}
	return res
}

func (e *env) change(t *testing.T) {
	t.Helper()
	gittest.Commit(t, e.git, e.src, "change", nil)
}

func (e *env) snapshots(t *testing.T) []string {
	t.Helper()
	names, _, err := scan(filepath.Join(e.job.Repo.Output, SnapshotsDir))
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func (e *env) dirNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(e.job.Repo.Output, SnapshotsDir))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestRunCreatedUnchanged(t *testing.T) {
	e := newEnv(t)
	res := e.run(t, Created)
	if res.Snapshot != "20261101T230001.000Z.bundle" || len(res.Pruned) != 0 {
		t.Errorf("first run: %+v", res)
	}
	if res := e.run(t, Unchanged); res.Snapshot != "" {
		t.Errorf("unchanged run: %+v", res)
	}
	e.change(t)
	if res := e.run(t, Created); res.Snapshot != "20261101T230002.000Z.bundle" {
		t.Errorf("after a change: %+v", res)
	}
	if got := e.snapshots(t); len(got) != 2 {
		t.Errorf("snapshots = %q, want 2", got)
	}
}

// Every snapshot restores with plain git, passes fsck --strict, and holds
// the source's refs as they were, through force-pushes and deleted branches.
func TestRunRoundTrip(t *testing.T) {
	e := newEnv(t)
	var states [][]string
	snapshot := func() {
		e.run(t, Created)
		states = append(states, gittest.Refs(t, e.git, e.src))
	}
	snapshot()
	gittest.Git(t, e.git, e.src, "switch", "--quiet", "feature")
	gittest.Git(t, e.git, e.src, "reset", "--quiet", "--hard", "HEAD~1") // force-push
	gittest.Commit(t, e.git, e.src, "rewritten", map[string]string{"other.bin": "\x00\xff"})
	gittest.Git(t, e.git, e.src, "switch", "--quiet", "main")
	snapshot()
	gittest.Git(t, e.git, e.src, "branch", "--delete", "--force", "same-tip")
	gittest.Git(t, e.git, e.src, "tag", "--delete", "v1")
	snapshot()

	names := e.snapshots(t)
	if len(names) != len(states) {
		t.Fatalf("snapshots = %q, want %d", names, len(states))
	}
	for i, name := range names {
		bundle := filepath.Join(e.job.Repo.Output, SnapshotsDir, name)
		restored := filepath.Join(t.TempDir(), "restored.git")
		gittest.Git(t, e.git, "", "clone", "--quiet", "--mirror", bundle, restored)
		gittest.Git(t, e.git, restored, "fsck", "--strict", "--no-progress")
		if got := gittest.Refs(t, e.git, restored); !slices.Equal(got, states[i]) {
			t.Errorf("snapshot %d restores refs\n%q\nwant\n%q", i+1, got, states[i])
		}
	}

	// A plain clone checks out the default branch, binary file included.
	work := filepath.Join(t.TempDir(), "work")
	gittest.Git(t, e.git, "", "clone", "--quiet", filepath.Join(e.job.Repo.Output, SnapshotsDir, names[0]), work)
	data, err := os.ReadFile(filepath.Join(work, "data.bin"))
	if err != nil || !bytes.Equal(data, []byte("\x00\x01\x02\xff\xfe binary \x00")) {
		t.Errorf("data.bin = %q, %v", data, err)
	}

	// After upstream renames its default branch, a snapshot still checks it out.
	gittest.Git(t, e.git, e.src, "branch", "--move", "main", "trunk")
	e.change(t)
	name := e.run(t, Created).Snapshot
	work = filepath.Join(t.TempDir(), "work")
	gittest.Git(t, e.git, "", "clone", "--quiet", filepath.Join(e.job.Repo.Output, SnapshotsDir, name), work)
	if branch := gittest.Git(t, e.git, work, "branch", "--show-current"); branch != "trunk" {
		t.Errorf("the clone checked out %q, want trunk", branch)
	}
}

func TestRunEmptyUpstream(t *testing.T) {
	e := newEnv(t)
	empty := filepath.Join(t.TempDir(), "empty.git")
	gittest.Git(t, e.git, "", "init", "--quiet", "--bare", empty)
	e.job.Repo.Input = empty

	e.run(t, Empty)
	if got := e.snapshots(t); len(got) != 0 {
		t.Errorf("snapshots = %q, want none", got)
	}
	if !strings.Contains(e.log.String(), "upstream has no refs") {
		t.Errorf("no warning about the empty upstream:\n%s", e.log)
	}
	gittest.Git(t, e.git, e.src, "push", "--quiet", empty, "main")
	e.run(t, Created)
}

func TestRunRetention(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(e.job.Repo.Output, SnapshotsDir)
	e.job.Repo.Retention = 2
	var created []string
	for range 4 {
		created = append(created, e.run(t, Created).Snapshot)
		e.change(t)
	}
	if got := e.snapshots(t); !slices.Equal(got, created[2:]) {
		t.Errorf("snapshots = %q, want the 2 latest %q", got, created[2:])
	}

	// Files that aren't snapshots stay, even when they look like one.
	others := []string{"notes.txt", "keep.bundle", "20261101T230000Z.bundle", ".notes.tmp"}
	for _, name := range others {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "20200101T000000.000Z.bundle"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := e.run(t, Created)
	if !slices.Equal(res.Pruned, created[2:3]) {
		t.Errorf("pruned %q, want %q", res.Pruned, created[2:3])
	}
	want := append(slices.Clone(others), "20200101T000000.000Z.bundle", created[3], res.Snapshot)
	slices.Sort(want)
	if got := e.dirNames(t); !slices.Equal(got, want) {
		t.Errorf("snapshots directory = %q, want %q", got, want)
	}

	// A lower retention takes effect without an upstream change...
	e.job.Repo.Retention = 1
	if res := e.run(t, Unchanged); !slices.Equal(res.Pruned, []string{created[3]}) {
		t.Errorf("unchanged run pruned %q, want %q", res.Pruned, created[3])
	}
	// ...and 0 keeps everything.
	e.job.Repo.Retention = 0
	for range 3 {
		e.change(t)
		if res := e.run(t, Created); len(res.Pruned) != 0 {
			t.Errorf("retention 0 pruned %q", res.Pruned)
		}
	}
	if got := e.snapshots(t); len(got) != 4 {
		t.Errorf("snapshots = %q, want 4", got)
	}
}

// On Windows, a snapshot that's open, as one being cloned from is, can't be
// deleted. The run says why and keeps its new snapshot, and a later run
// deletes the old one.
func TestRunRetentionOpenSnapshot(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("elsewhere, an open file can be deleted")
	}
	e := newEnv(t)
	e.job.Repo.Retention = 1
	old := e.run(t, Created).Snapshot
	f, err := os.Open(filepath.Join(e.job.Repo.Output, SnapshotsDir, old))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	e.change(t)
	res, err := e.job.Run(t.Context())
	if err == nil || !strings.HasPrefix(err.Error(), "retention: ") || res.Status != Created || len(res.Pruned) != 0 {
		t.Fatalf("Run = %+v, %v; want a new snapshot and a retention error", res, err)
	}
	if got := e.snapshots(t); !slices.Equal(got, []string{old, res.Snapshot}) {
		t.Errorf("snapshots = %q, want %q", got, []string{old, res.Snapshot})
	}

	_ = f.Close()
	if res := e.run(t, Unchanged); !slices.Equal(res.Pruned, []string{old}) {
		t.Errorf("pruned %q, want %q", res.Pruned, []string{old})
	}
}

func TestRunFailureDeletesNothing(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		e.run(t, Created)
		e.change(t)
	}
	before := e.dirNames(t)
	mirror := filepath.Join(e.job.Repo.Output, MirrorDir)
	refs := gittest.Refs(t, e.git, mirror)

	// The input is gone, and retention would now keep only 1 snapshot.
	if err := os.Rename(e.src, e.src+"-gone"); err != nil {
		t.Fatal(err)
	}
	e.job.Repo.Retention = 1
	if _, err := e.job.Run(t.Context()); err == nil {
		t.Fatal("Run succeeded without its input")
	}
	if got := e.dirNames(t); !slices.Equal(got, before) {
		t.Errorf("after a failed run: snapshots directory = %q, want %q", got, before)
	}
	if got := gittest.Refs(t, e.git, mirror); !slices.Equal(got, refs) {
		t.Errorf("after a failed run: mirror refs = %q, want %q", got, refs)
	}
}

// A clock that doesn't move forward, or goes back, would give the new
// snapshot the oldest name, and retention would prune it first. So it's
// named just after the newest.
func TestRunClockBehind(t *testing.T) {
	for name, delta := range map[string]time.Duration{"same time": 0, "earlier": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			at := time.Date(2026, 11, 1, 23, 0, 0, 0, time.UTC)
			e.job.Now = func() time.Time { return at }
			e.run(t, Created)

			at = at.Add(delta)
			e.job.Repo.Retention = 1
			e.change(t)
			res := e.run(t, Created)
			if res.Snapshot != "20261101T230000.001Z.bundle" {
				t.Errorf("snapshot = %s, want one just after 20261101T230000.000Z.bundle", res.Snapshot)
			}
			if got := e.dirNames(t); !slices.Equal(got, []string{res.Snapshot}) {
				t.Errorf("snapshots directory = %q, want only the new snapshot", got)
			}
			if !strings.Contains(e.log.String(), "the clock is behind the newest snapshot") {
				t.Errorf("no warning about the clock:\n%s", e.log)
			}
		})
	}
}

// When upstream makes another branch the default, without changing any
// branch, the next snapshot must restore to it.
func TestRunDefaultBranchChange(t *testing.T) {
	e := newEnv(t)
	e.run(t, Created)
	gittest.Git(t, e.git, e.src, "switch", "--quiet", "feature")
	name := e.run(t, Created).Snapshot
	work := filepath.Join(t.TempDir(), "work")
	gittest.Git(t, e.git, "", "clone", "--quiet", filepath.Join(e.job.Repo.Output, SnapshotsDir, name), work)
	if branch := gittest.Git(t, e.git, work, "branch", "--show-current"); branch != "feature" {
		t.Errorf("the clone checked out %q, want feature", branch)
	}
}

// The mirror switches to the new input before fetching, so the warning must
// come even if that first fetch fails.
func TestRunInputChangedFetchFails(t *testing.T) {
	e := newEnv(t)
	e.run(t, Created)
	e.job.Repo.Input = filepath.Join(t.TempDir(), "missing")
	if _, err := e.job.Run(t.Context()); err == nil {
		t.Fatal("Run succeeded")
	}
	if !strings.Contains(e.log.String(), "the input changed") {
		t.Errorf("no warning about the changed input:\n%s", e.log)
	}
}

func TestMatchesTimeout(t *testing.T) {
	e := newEnv(t)
	name := e.run(t, Created).Snapshot
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	path := filepath.Join(e.job.Repo.Output, SnapshotsDir, name)
	if _, err := matches(ctx, e.git, e.job.Log, filepath.Join(e.job.Repo.Output, MirrorDir), path, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
	if strings.Contains(e.log.String(), "can't read") {
		t.Errorf("a cancelled run blamed the snapshot:\n%s", e.log)
	}
}

// Whatever already has the new snapshot's name stays.
func TestRunNeverOverwrites(t *testing.T) {
	e := newEnv(t)
	taken := filepath.Join(e.job.Repo.Output, SnapshotsDir, "20261101T230001.000Z.bundle")
	if err := os.MkdirAll(filepath.Join(taken, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.job.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(taken, "inside")); err != nil {
		t.Errorf("what had the name changed: %v", err)
	}
	if got := e.dirNames(t); !slices.Equal(got, []string{filepath.Base(taken)}) {
		t.Errorf("snapshots directory = %q", got)
	}
}

func TestRunRemovesTemporaryFiles(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(e.job.Repo.Output, SnapshotsDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	leftovers := []string{".20261101T220000.000Z.bundle.tmp", ".20261101T220000.000Z.bundle.tmp.lock"}
	for _, name := range append(slices.Clone(leftovers), ".notes.tmp") {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A directory with a leftover's name isn't one, and mustn't fail the run.
	if err := os.MkdirAll(filepath.Join(dir, ".20261101T210000.000Z.bundle.tmp", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	// An interrupted test restore, which the new one would clash with.
	restore := filepath.Join(e.job.Repo.Output, TestRestoreDir)
	if err := os.MkdirAll(filepath.Join(restore, "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := e.run(t, Created)
	if got, want := e.dirNames(t), []string{".20261101T210000.000Z.bundle.tmp", ".notes.tmp", res.Snapshot}; !slices.Equal(got, want) {
		t.Errorf("snapshots directory = %q, want %q", got, want)
	}
	// This run's own test restore is gone too.
	if _, err := os.Stat(restore); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("test restore: %v, want it gone", err)
	}
	if e.log.Len() != 0 {
		t.Errorf("unexpected warnings:\n%s", e.log)
	}
}

func TestRunUnreadableNewest(t *testing.T) {
	for name, content := range map[string][]byte{"garbage": []byte("garbage"), "zeros": make([]byte, 1<<20)} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			name := e.run(t, Created).Snapshot
			if err := os.WriteFile(filepath.Join(e.job.Repo.Output, SnapshotsDir, name), content, 0o644); err != nil {
				t.Fatal(err)
			}
			e.run(t, Created)
			if want := `can't read the newest snapshot's refs: a new one is due" snapshot=` + name; !strings.Contains(e.log.String(), want) {
				t.Errorf("logs lack %q:\n%s", want, e.log)
			}
		})
	}
}

// An unchanged run reads the newest snapshot whole: damage since it was
// written means a new snapshot.
func TestRunDamagedNewest(t *testing.T) {
	e := newEnv(t)
	name := e.run(t, Created).Snapshot
	path := filepath.Join(e.job.Repo.Output, SnapshotsDir, name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(data) - 30; i < len(data)-26; i++ { // in the pack, before its checksum
		data[i] ^= 0xff
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	e.run(t, Created)
	if want := `msg="the newest snapshot is damaged: a new one is due" snapshot=` + name; !strings.Contains(e.log.String(), want) {
		t.Errorf("logs lack %q:\n%s", want, e.log)
	}
	// Only retention deletes snapshots, damaged or not.
	if got := e.snapshots(t); len(got) != 2 || got[0] != name {
		t.Errorf("snapshots = %q, want %s and a new one", got, name)
	}
	e.run(t, Unchanged)
}

// Damage in the mirror passes every check that reads the bundle's bytes. Only
// the test restore catches it, and the check of the mirror then says where it
// is.
func TestRunTestRestore(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("test_restore %v", on), func(t *testing.T) {
			e := newEnv(t)
			e.job.Repo.TestRestore = on
			e.run(t, Created)
			mirror := filepath.Join(e.job.Repo.Output, MirrorDir)
			// A blob under 50 bytes: git doesn't read it to look for deltas.
			if err := gittest.DamageObject(t.Context(), e.git, mirror, "HEAD:README"); err != nil {
				t.Fatal(err)
			}
			e.change(t)
			res, err := e.job.Run(t.Context())

			if !on {
				// What turning it off risks: a snapshot that doesn't restore.
				if err != nil || res.Status != Created {
					t.Fatalf("Run = %+v, %v", res, err)
				}
				bundle := filepath.Join(e.job.Repo.Output, SnapshotsDir, res.Snapshot)
				if _, err := e.git.Run(t.Context(), "", "clone", "--quiet", "--mirror", bundle, filepath.Join(t.TempDir(), "restored")); err == nil {
					t.Error("the snapshot restores: the test damaged nothing")
				}
				return
			}
			want := "; the mirror is damaged: delete " + mirror + ", and the next run clones it again: "
			if err == nil || !strings.HasPrefix(err.Error(), "test restore: ") || !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want a failed test restore, then %q", err, want)
			}
			if res.Status != "" || res.Snapshot != "" {
				t.Errorf("a failed run reports %+v", res)
			}
			if got := e.dirNames(t); len(got) != 1 {
				t.Errorf("snapshots directory = %q, want the first snapshot only", got)
			}
			if _, err := os.Stat(filepath.Join(e.job.Repo.Output, TestRestoreDir)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("test restore: %v, want it gone", err)
			}

			// As the error says.
			if err := os.RemoveAll(mirror); err != nil {
				t.Fatal(err)
			}
			e.run(t, Created)
		})
	}
}

// A test restore that fails with the mirror intact blames only the snapshot.
func TestRunTestRestoreMirrorIntact(t *testing.T) {
	e := newEnv(t)
	// Only the test restore starts with -c core.fsync=none.
	e.job.Git = gittest.FakeGit(t, e.git.Env, `if [ "$2" = core.fsync=none ]; then echo "fatal: simulated" >&2; exit 128; fi
exec "$GIT" "$@"`)
	_, err := e.job.Run(t.Context())
	if err == nil || !strings.HasPrefix(err.Error(), "test restore: ") || !strings.HasSuffix(err.Error(), ": fatal: simulated") {
		t.Fatalf("error = %v, want the failed test restore alone", err)
	}
	if got := e.dirNames(t); len(got) != 0 {
		t.Errorf("snapshots directory = %q, want it empty", got)
	}
}

// Damage in the mirror's packs can also make bundle create fail, as a damaged
// tree would. That error names the damaged mirror too. A failure that isn't
// git's, such as refs that don't match, doesn't. Both are simulated, over a
// damaged blob.
func TestRunFailureDamagedMirror(t *testing.T) {
	// git gets --git-dir=<mirror> bundle create --quiet <path> --all.
	tests := map[string]struct{ script, prefix, suffix string }{
		"bundle create fails": {
			script: `if [ "$2 $3" = "bundle create" ]; then echo "fatal: simulated" >&2; exit 128; fi
exec "$GIT" "$@"`,
			prefix: "create the snapshot: ",
			suffix: ": fatal: simulated; the mirror is damaged: delete <mirror>, and the next run clones it again: ",
		},
		"refs differ": {
			script: `if [ "$2 $3" = "bundle create" ]; then exec "$GIT" "$1" bundle create --quiet "$5" refs/heads/main; fi
exec "$GIT" "$@"`,
			prefix: "the snapshot's refs differ from the mirror's",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.run(t, Created)
			mirror := filepath.Join(e.job.Repo.Output, MirrorDir)
			if err := gittest.DamageObject(t.Context(), e.git, mirror, "HEAD:README"); err != nil {
				t.Fatal(err)
			}
			e.change(t)
			e.job.Git = gittest.FakeGit(t, e.git.Env, tt.script)
			_, err := e.job.Run(t.Context())
			if err == nil || !strings.HasPrefix(err.Error(), tt.prefix) {
				t.Fatalf("error = %v, want it to start with %q", err, tt.prefix)
			}
			if blamed, want := strings.Contains(err.Error(), "the mirror is damaged"), tt.suffix != ""; blamed != want {
				t.Errorf("error = %v, blames the mirror: %v, want %v", err, blamed, want)
			}
			if want := strings.ReplaceAll(tt.suffix, "<mirror>", mirror); !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want %q", err, want)
			}
		})
	}
}

func TestRunWarnings(t *testing.T) {
	e := newEnv(t)
	e.run(t, Created)
	if e.log.Len() != 0 {
		t.Errorf("unexpected warnings:\n%s", e.log)
	}

	// The input moved.
	moved := filepath.Join(t.TempDir(), "moved.git")
	gittest.Git(t, e.git, "", "clone", "--quiet", "--bare", e.src, moved)
	e.job.Repo.Input = moved
	e.run(t, Unchanged)
	if !strings.Contains(e.log.String(), `msg="the input changed: the mirror now fetches from it" was=`+e.src) {
		t.Errorf("no warning about the changed input:\n%s", e.log)
	}

	// The repository starts using LFS.
	e.log.Reset()
	e.job.Repo.Input = e.src
	gittest.Commit(t, e.git, e.src, "lfs", map[string]string{".gitattributes": "*.bin filter=lfs diff=lfs merge=lfs -text\n"})
	e.run(t, Created)
	if !strings.Contains(e.log.String(), "the repository uses Git LFS") {
		t.Errorf("no warning about LFS:\n%s", e.log)
	}
}

func TestRunTimeout(t *testing.T) {
	e := newEnv(t)
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer hang.Close()
	e.job.Repo.Input = hang.URL + "/repo.git"
	e.job.Repo.Timeout = time.Second

	start := time.Now()
	_, err := e.job.Run(t.Context())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want the timeout", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("Run took %v with a 1s timeout", d)
	}
}

// A backup needs no program but git: with only git on PATH, it still works.
func TestRunOnlyGit(t *testing.T) {
	e := newEnv(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	git := filepath.Join(bin, "git")
	if runtime.GOOS == "windows" {
		// Git for Windows finds its parts next to git.exe, so it can't move.
		bin, git = filepath.Dir(realGit), realGit
	} else if err := os.Symlink(realGit, git); err != nil {
		t.Fatal(err)
	}
	env := slices.DeleteFunc(slices.Clone(e.git.Env), func(kv string) bool { return strings.HasPrefix(kv, "PATH=") })
	e.job.Git = &gitcmd.Runner{Path: git, Env: append(env, "PATH="+bin)}
	e.run(t, Created)
	e.change(t)
	e.run(t, Created)
}

// A snapshot that doesn't verify, or that misses refs, never gets a
// snapshot's name.
func TestRunRejectsBadSnapshots(t *testing.T) {
	// git gets --git-dir=<mirror> bundle create --quiet <path> --all.
	scripts := map[string]string{
		// Damages the pack, which only CheckPack notices.
		"damaged": `"$GIT" "$@" || exit
if [ "$2 $3" = "bundle create" ]; then
	size=$(wc -c < "$5")
	printf XXXX | dd of="$5" bs=1 seek=$((size - 30)) conv=notrunc 2>/dev/null
fi`,
		// Writes a valid bundle of main only.
		"missing refs": `if [ "$2 $3" = "bundle create" ]; then
	exec "$GIT" "$1" bundle create --quiet "$5" refs/heads/main
fi
exec "$GIT" "$@"`,
		// Reports success without writing anything.
		"no file": `if [ "$2 $3" = "bundle create" ]; then exit 0; fi
exec "$GIT" "$@"`,
		"unreadable refs": `if [ "$2 $3" = "bundle list-heads" ]; then echo "fatal: simulated" >&2; exit 128; fi
exec "$GIT" "$@"`,
	}
	for name, script := range scripts {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.job.Repo.TestRestore = false // it would hide what the other checks miss
			e.job.Git = gittest.FakeGit(t, e.git.Env, script)
			res, err := e.job.Run(t.Context())
			if err == nil {
				t.Fatal("Run succeeded")
			}
			if res.Status != "" || res.Snapshot != "" {
				t.Errorf("a failed run reports %+v", res)
			}
			if got := e.dirNames(t); len(got) != 0 {
				t.Errorf("snapshots directory = %q, want it empty", got)
			}
		})
	}
}

func TestRunOutputIsAFile(t *testing.T) {
	e := newEnv(t)
	if err := os.WriteFile(e.job.Repo.Output, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err := e.job.Run(t.Context()); err == nil {
		t.Errorf("Run = %+v, nil; want an error", res)
	}
	if data, err := os.ReadFile(e.job.Repo.Output); err != nil || string(data) != "mine" {
		t.Errorf("the file at the output holds %q, %v", data, err)
	}
}

// A file where the mirror should be is someone else's: the run leaves it alone.
func TestRunMirrorIsAFile(t *testing.T) {
	e := newEnv(t)
	path := filepath.Join(e.job.Repo.Output, MirrorDir)
	if err := os.Mkdir(e.job.Repo.Output, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res, err := e.job.Run(t.Context()); err == nil {
		t.Errorf("Run = %+v, nil; want an error", res)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "mine" {
		t.Errorf("the file at the mirror's path holds %q, %v", data, err)
	}
}

// Refs that can't be read fail the run. Taken for an upstream without refs,
// they would pass as a successful run.
func TestRunUnreadableRefs(t *testing.T) {
	e := newEnv(t)
	e.job.Git = gittest.FakeGit(t, e.git.Env, `if [ "$2 $3" = "show-ref --head" ]; then echo "fatal: simulated" >&2; exit 128; fi
exec "$GIT" "$@"`)
	res, err := e.job.Run(t.Context())
	if err == nil || !strings.HasPrefix(err.Error(), "read the mirror's refs: ") || res.Status != "" {
		t.Errorf("Run = %+v, %v; want an error about the refs", res, err)
	}
}

// stopAtNewestSnapshot returns a context that ends once the job's git reads the
// newest snapshot's refs, where it hangs.
func (e *env) stopAtNewestSnapshot(t *testing.T) context.Context {
	t.Helper()
	reached := filepath.Join(t.TempDir(), "reached")
	e.job.Git = gittest.FakeGit(t, e.git.Env, `if [ "$2 $3" = "bundle list-heads" ]; then : > '`+reached+`'; exec sleep 60; fi
exec "$GIT" "$@"`)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() {
		defer cancel()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(reached); err == nil {
				return
			}
		}
	}()
	return ctx
}

// Stopped while it reads the newest snapshot, a run doesn't take it for a
// damaged one, which would add a new snapshot.
func TestRunStoppedAtNewestSnapshot(t *testing.T) {
	e := newEnv(t)
	first := e.run(t, Created).Snapshot
	if _, err := e.job.Run(e.stopAtNewestSnapshot(t)); !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "check the newest snapshot: ") {
		t.Errorf("error = %v, want the cancellation at the newest snapshot", err)
	}
	if got := e.dirNames(t); !slices.Equal(got, []string{first}) {
		t.Errorf("snapshots directory = %q, want only %q", got, first)
	}
	if e.log.Len() != 0 {
		t.Errorf("unexpected warnings:\n%s", e.log)
	}
}

// A run that can't delete an old snapshot fails, but deletes the others and
// reports its new one.
func TestRunRetentionFails(t *testing.T) {
	e := newEnv(t)
	var old []string
	for range 2 {
		old = append(old, e.run(t, Created).Snapshot)
		e.change(t)
	}
	// Once the run has listed the snapshots, a directory that isn't empty takes
	// the oldest one's place: even root can't delete it as a file.
	stuck := filepath.Join(e.job.Repo.Output, SnapshotsDir, old[0])
	e.job.Git = gittest.FakeGit(t, e.git.Env, `if [ "$2 $3" = "bundle create" ]; then
	rm '`+stuck+`' && mkdir '`+stuck+`' && : > '`+stuck+`/file' || exit
fi
exec "$GIT" "$@"`)
	e.job.Repo.Retention = 1
	res, err := e.job.Run(t.Context())
	if err == nil || !strings.HasPrefix(err.Error(), "retention: ") || !strings.Contains(err.Error(), old[0]) {
		t.Errorf("error = %v, want one about retention and %s", err, old[0])
	}
	if res.Status != Created || !slices.Equal(res.Pruned, old[1:]) {
		t.Errorf("Run = %+v, want a new snapshot and %q pruned", res, old[1:])
	}
	if got, want := e.dirNames(t), []string{old[0], res.Snapshot}; !slices.Equal(got, want) {
		t.Errorf("snapshots directory = %q, want %q", got, want)
	}
}

// Log is optional: without it, warnings go nowhere.
func TestRunWithoutLog(t *testing.T) {
	e := newEnv(t)
	e.job.Log = nil
	gittest.Commit(t, e.git, e.src, "lfs", map[string]string{".gitattributes": "*.bin filter=lfs\n"})
	e.run(t, Created) // warns about LFS
}

// An upstream that loses every ref prunes nothing: the snapshots are all
// that's left of it.
func TestRunUpstreamEmptied(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		e.run(t, Created)
		e.change(t)
	}
	before := e.dirNames(t)
	for _, ref := range gittest.Refs(t, e.git, e.src) {
		gittest.Git(t, e.git, e.src, "update-ref", "-d", strings.Fields(ref)[1])
	}
	e.job.Repo.Retention = 1
	e.run(t, Empty)
	if got := e.dirNames(t); !slices.Equal(got, before) {
		t.Errorf("snapshots directory = %q, want %q", got, before)
	}
}

// The review refs of each kind of forge, as the tests give them to a source.
var reviewNames = []string{"refs/pull/1/head", "refs/merge-requests/1/head", "refs/pull-requests/1/from"}

func TestWithout(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef01234567 "
	var refs, want []string
	for _, name := range reviewNames {
		refs = append(refs, id+name)
	}
	// Each prefix starts at refs/ and ends with "/".
	for _, name := range []string{"HEAD", "refs/heads/main", "refs/heads/pull/1", "refs/tags/merge-requests/1", "refs/pulls/1", "refs/pull", "refs/notes/commits", "refs/pipelines/1"} {
		refs = append(refs, id+name)
		want = append(want, id+name)
	}
	before := slices.Clone(refs)
	if got := without(refs, reviewRefs); !slices.Equal(got, want) {
		t.Errorf("without review refs =\n%q\nwant\n%q", got, want)
	}
	if !slices.Equal(refs, before) {
		t.Errorf("without changed its argument:\n%q", refs)
	}
	if got := without(refs, nil); !slices.Equal(got, refs) {
		t.Errorf("without nothing =\n%q\nwant every ref", got)
	}
}

// newest restores the newest snapshot with git clone --mirror, and returns
// the clone.
func (e *env) newest(t *testing.T) string {
	t.Helper()
	names := e.snapshots(t)
	if len(names) == 0 {
		t.Fatal("no snapshot")
	}
	restored := filepath.Join(t.TempDir(), "restored.git")
	gittest.Git(t, e.git, "", "clone", "--quiet", "--mirror", filepath.Join(e.job.Repo.Output, SnapshotsDir, names[len(names)-1]), restored)
	return restored
}

// offBranch commits msg on top of HEAD in the source, on no branch, and
// returns the commit.
func (e *env) offBranch(t *testing.T, msg string) string {
	t.Helper()
	return gittest.Git(t, e.git, e.src, "commit-tree", "-p", "HEAD", "-m", msg, "HEAD^{tree}")
}

// Snapshots leave out the review refs, and the commits only they reach,
// unless pull_requests is true. Refs that look like them stay. Switching the
// setting takes a snapshot at the next run, either way.
func TestRunPullRequests(t *testing.T) {
	e := newEnv(t)
	review := e.offBranch(t, "review")
	for _, name := range reviewNames {
		gittest.Git(t, e.git, e.src, "update-ref", name, review)
	}
	for _, name := range []string{"refs/heads/pull/1", "refs/tags/merge-requests/1", "refs/pipelines/1"} {
		gittest.Git(t, e.git, e.src, "update-ref", name, "HEAD")
	}
	gittest.Git(t, e.git, e.src, "notes", "add", "--message", "a note", "HEAD")

	// check checks the newest snapshot against the source.
	check := func(pullRequests bool) {
		t.Helper()
		var want, missing []string
		for _, ref := range gittest.Refs(t, e.git, e.src) {
			if pullRequests || !slices.Contains(reviewNames, strings.Fields(ref)[1]) {
				want = append(want, ref)
			} else {
				missing = append(missing, strings.Fields(ref)[0])
			}
		}
		restored := e.newest(t)
		if got := gittest.Refs(t, e.git, restored); !slices.Equal(got, want) {
			t.Errorf("pull_requests %v: the snapshot restores\n%q\nwant\n%q", pullRequests, got, want)
		}
		for _, id := range missing {
			if _, err := e.git.Run(t.Context(), restored, "cat-file", "-e", id); err == nil {
				t.Errorf("pull_requests %v: the snapshot holds %s, which only review refs reach", pullRequests, id)
			}
		}
	}

	e.run(t, Created)
	check(false)
	gittest.Git(t, e.git, e.src, "update-ref", "refs/pull/1/head", e.offBranch(t, "review, updated"))
	e.run(t, Unchanged)

	e.job.Repo.PullRequests = true
	e.run(t, Created)
	check(true)
	e.run(t, Unchanged)
	gittest.Git(t, e.git, e.src, "update-ref", "refs/merge-requests/1/head", e.offBranch(t, "review, commented"))
	e.run(t, Created)
	check(true)

	e.job.Repo.PullRequests = false
	e.run(t, Created)
	check(false)
	e.run(t, Unchanged)
}

// An upstream left with only review refs has nothing to snapshot unless
// pull_requests is true. As with no refs at all, the run prunes nothing, and
// its warning says why.
func TestRunOnlyReviewRefs(t *testing.T) {
	e := newEnv(t)
	e.run(t, Created)
	e.change(t)
	e.run(t, Created)
	before := e.dirNames(t)
	for _, name := range reviewNames {
		gittest.Git(t, e.git, e.src, "update-ref", name, e.offBranch(t, name))
	}
	for _, ref := range gittest.Refs(t, e.git, e.src) {
		if name := strings.Fields(ref)[1]; name != "HEAD" && !slices.Contains(reviewNames, name) {
			gittest.Git(t, e.git, e.src, "update-ref", "-d", name)
		}
	}

	e.job.Repo.Retention = 1
	e.run(t, Empty)
	if want := `level=WARN msg="upstream has only pull request refs, and pull_requests is false: no snapshot"`; !strings.Contains(e.log.String(), want) {
		t.Errorf("logs lack %q:\n%s", want, e.log)
	}
	if strings.Contains(e.log.String(), "upstream has no refs") {
		t.Errorf("the warning says upstream has no refs:\n%s", e.log)
	}
	if got := e.dirNames(t); !slices.Equal(got, before) {
		t.Errorf("snapshots directory = %q, want %q", got, before)
	}

	e.job.Repo.PullRequests = true
	e.run(t, Created)
	if got, want := gittest.Refs(t, e.git, e.newest(t)), gittest.Refs(t, e.git, e.src); !slices.Equal(got, want) {
		t.Errorf("the snapshot restores\n%q\nwant\n%q", got, want)
	}
}

// HEAD stays in a snapshot even when it points at a review ref that the
// snapshot leaves out, as it stays in the fingerprint, so the two match.
func TestRunHeadOnReviewRef(t *testing.T) {
	e := newEnv(t)
	gittest.Git(t, e.git, e.src, "update-ref", "refs/pull/1/head", "feature")
	gittest.Git(t, e.git, e.src, "symbolic-ref", "HEAD", "refs/pull/1/head")
	e.run(t, Created)
	want := slices.DeleteFunc(gittest.Refs(t, e.git, e.src), func(ref string) bool { return strings.HasSuffix(ref, " refs/pull/1/head") })
	if got := gittest.Refs(t, e.git, e.newest(t)); !slices.Equal(got, want) {
		t.Errorf("the snapshot restores\n%q\nwant\n%q", got, want)
	}
	e.run(t, Unchanged)
}

func TestRunUsesSSHKey(t *testing.T) {
	e := newEnv(t)
	log := filepath.Join(t.TempDir(), "ssh-command")
	e.job.Git = gittest.FakeGit(t, e.git.Env, `echo "$GIT_SSH_COMMAND" >> '`+log+`'
exec "$GIT" "$@"`)
	e.job.Repo.SSHKey = "/keys/id_ed25519"
	e.run(t, Created)
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "-i '/keys/id_ed25519'") {
		t.Errorf("git ran with GIT_SSH_COMMAND:\n%s", data)
	}
}

// A fresh clone already has upstream's default branch, so the first run
// doesn't ask for it. Later, failing to read it doesn't fail the run: HEAD
// only has to catch up eventually.
func TestRunFollowHead(t *testing.T) {
	e := newEnv(t)
	log := filepath.Join(t.TempDir(), "args")
	e.job.Git = gittest.FakeGit(t, e.git.Env, `echo "$2" >> '`+log+`'
if [ "$2" = ls-remote ] && [ -e '`+log+`.fail' ]; then echo "ls-remote failed" >&2; exit 1; fi
exec "$GIT" "$@"`)
	e.run(t, Created)
	if data, _ := os.ReadFile(log); strings.Contains(string(data), "ls-remote") {
		t.Error("the first run asked for upstream's default branch")
	}

	if err := os.WriteFile(log+".fail", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.run(t, Unchanged)
	if !strings.Contains(e.log.String(), "can't read upstream's default branch") {
		t.Errorf("no warning:\n%s", e.log)
	}
}

// Upstream's HEAD needn't be on a branch. The mirror's then stays on its own.
func TestRunUpstreamDetached(t *testing.T) {
	e := newEnv(t)
	e.run(t, Created)
	gittest.Git(t, e.git, e.src, "switch", "--quiet", "--detach", "feature")
	e.run(t, Unchanged)
	if head := gittest.Git(t, e.git, filepath.Join(e.job.Repo.Output, MirrorDir), "symbolic-ref", "HEAD"); head != "refs/heads/main" {
		t.Errorf("the mirror's HEAD = %s, want it unchanged", head)
	}
	if e.log.Len() != 0 {
		t.Errorf("unexpected warnings:\n%s", e.log)
	}
}

// By then the snapshot is safe, so a failed gc fails nothing.
func TestRunHousekeepingFails(t *testing.T) {
	e := newEnv(t)
	// git gets --git-dir=<mirror> -c gc.autoDetach=false gc.
	e.job.Git = gittest.FakeGit(t, e.git.Env, `if [ "$4" = gc ]; then echo "fatal: simulated" >&2; exit 128; fi
exec "$GIT" "$@"`)
	e.run(t, Created)
	if want := `level=WARN msg="git gc failed" err="git `; !strings.Contains(e.log.String(), want) {
		t.Errorf("logs lack %q:\n%s", want, e.log)
	}
}

func TestRunOddNames(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(e.job.Repo.Output, SnapshotsDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The shape of a snapshot, but not a time: not one, so not the newest.
	odd := "20261340T999999.000Z.bundle"
	if err := os.WriteFile(filepath.Join(dir, odd), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.job.Repo.Retention = 1
	first := e.run(t, Created).Snapshot
	e.change(t)
	second := e.run(t, Created).Snapshot
	if got := e.dirNames(t); !slices.Equal(got, []string{second, odd}) {
		t.Errorf("snapshots directory = %q, want %q and the odd file", got, second)
	}
	if first >= second {
		t.Errorf("snapshots %s then %s", first, second)
	}

	// After the last representable time, there's no name left.
	last := "99991231T235959.999Z.bundle"
	if err := os.WriteFile(filepath.Join(dir, last), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.change(t)
	if _, err := e.job.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "can't name a snapshot after "+last) {
		t.Errorf("error = %v", err)
	}
}

// A leftover git lock under the name a retry will use mustn't block it.
func TestRunLeftoverLock(t *testing.T) {
	e := newEnv(t)
	at := time.Date(2026, 11, 1, 23, 0, 0, 0, time.UTC)
	e.job.Now = func() time.Time { return at } // the clock is stuck: retries reuse a name
	e.run(t, Created)
	leftover := filepath.Join(e.job.Repo.Output, SnapshotsDir, ".20261101T230000.001Z.bundle.tmp.lock")
	if err := os.WriteFile(leftover, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.change(t)
	if res := e.run(t, Created); res.Snapshot != "20261101T230000.001Z.bundle" {
		t.Errorf("snapshot = %s", res.Snapshot)
	}
}

// Where the output can't be locked, a run warns and backs up anyway. It leaves
// git's lock files alone: another go-git-em's git could hold them.
func TestRunNoLocks(t *testing.T) {
	lockOutput = func(string) (func(), error) { return nil, fmt.Errorf("%w: operation not supported", errNoLocks) }
	t.Cleanup(func() { lockOutput = lock })
	e := newEnv(t)
	e.run(t, Created)
	if want := `msg="can't lock the output: two go-git-em processes could use it at once" err="files can't be locked here: operation not supported"`; !strings.Contains(e.log.String(), want) {
		t.Errorf("logs lack %q:\n%s", want, e.log)
	}
	old := e.gitLock(t, "shallow.lock", time.Hour)
	e.run(t, Unchanged)
	if _, err := os.Stat(old); err != nil {
		t.Errorf("git's lock file: %v", err)
	}
}

// gitLock writes the lock file name in the mirror, last changed age ago, and
// returns its path.
func (e *env) gitLock(t *testing.T, name string, age time.Duration) string {
	t.Helper()
	path := filepath.Join(e.job.Repo.Output, MirrorDir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	mtime := time.Now().Add(-age)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return path
}
