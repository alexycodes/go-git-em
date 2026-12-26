package backup

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexycodes/go-git-em/internal/gittest"
	"github.com/alexycodes/go-git-em/internal/mirror"
)

// dryRun runs a dry run, checks that it changed nothing in the output, and
// returns its result.
func (e *env) dryRun(t *testing.T, want Status) DryRunResult {
	t.Helper()
	before := listing(t, e.job.Repo.Output)
	res, err := e.job.DryRun(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != want {
		t.Fatalf("dry run: status = %s, want %s", res.Status, want)
	}
	if after := listing(t, e.job.Repo.Output); after != before {
		t.Errorf("the dry run changed the output from\n%s\nto\n%s", before, after)
	}
	return res
}

// listing is gittest.Listing, which fails t.
func listing(t *testing.T, dir string) string {
	t.Helper()
	lines, err := gittest.Listing(dir)
	if err != nil {
		t.Fatal(err)
	}
	return lines
}

// scene is an env with the steps that set up TestDryRunPredictsRun's cases.
type scene struct {
	*env
	t *testing.T
}

func (s scene) backUp() {
	s.t.Helper()
	s.run(s.t, Created)
}

func (s scene) commit() {
	s.t.Helper()
	s.change(s.t)
}

func (s scene) threeSnapshots() {
	s.t.Helper()
	for range 3 {
		s.commit()
		s.backUp()
	}
}

// inSrc runs git in the source.
func (s scene) inSrc(args ...string) {
	s.t.Helper()
	gittest.Git(s.t, s.git, s.src, args...)
}

// deleteRefs deletes the source's refs but those named keep.
func (s scene) deleteRefs(keep ...string) {
	s.t.Helper()
	for _, ref := range gittest.Refs(s.t, s.git, s.src) {
		if name := strings.Fields(ref)[1]; name != "HEAD" && !slices.Contains(keep, name) {
			s.inSrc("update-ref", "-d", name)
		}
	}
}

func (s scene) deleteMirror() {
	s.t.Helper()
	if err := os.RemoveAll(filepath.Join(s.job.Repo.Output, MirrorDir)); err != nil {
		s.t.Fatal(err)
	}
}

// damageNewest inverts 4 bytes of the newest snapshot, from at, or from that
// far before its end if at is negative.
func (s scene) damageNewest(at int) {
	s.t.Helper()
	names := s.snapshots(s.t)
	path := filepath.Join(s.job.Repo.Output, SnapshotsDir, names[len(names)-1])
	data, err := os.ReadFile(path)
	if err != nil {
		s.t.Fatal(err)
	}
	if at < 0 {
		at += len(data)
	}
	for i := range 4 {
		data[at+i] ^= 0xff
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		s.t.Fatal(err)
	}
}

// Whatever the state of upstream and the output, a run does what a dry run
// just said.
func TestDryRunPredictsRun(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(s scene)
		want   Status // the run's
		pruned int
	}{
		{"no output yet", func(scene) {}, Created, 0},
		{"unchanged", func(s scene) { s.backUp() }, Unchanged, 0},
		{"changed", func(s scene) { s.backUp(); s.commit() }, Created, 0},
		{"branch deleted", func(s scene) { s.backUp(); s.inSrc("branch", "-D", "same-tip") }, Created, 0},
		{"new default branch", func(s scene) { s.backUp(); s.inSrc("switch", "--quiet", "feature") }, Created, 0},
		// A bundle can't tell apart branches that share a commit.
		{"new default branch on the same commit", func(s scene) { s.backUp(); s.inSrc("switch", "--quiet", "same-tip") }, Unchanged, 0},
		{"upstream is a clone", func(s scene) { // with refs/remotes/origin/HEAD
			clone := filepath.Join(s.t.TempDir(), "clone")
			gittest.Git(s.t, s.git, "", "clone", "--quiet", s.src, clone)
			s.job.Repo.Input = clone
			s.backUp()
		}, Unchanged, 0},

		// The mirror's HEAD stays where it is when upstream's isn't on a branch.
		{"HEAD detached", func(s scene) { s.backUp(); s.inSrc("switch", "--quiet", "--detach", "feature") }, Unchanged, 0},
		{"HEAD detached from the start, then moved", func(s scene) {
			s.inSrc("switch", "--quiet", "--detach", "v1") // on no branch's tip
			s.backUp()
			s.inSrc("switch", "--quiet", "--detach", "feature")
		}, Unchanged, 0},
		{"HEAD detached, and the mirror ahead of the snapshots", func(s scene) {
			// As after a run that failed to write its snapshot.
			s.backUp()
			s.commit()
			m := &mirror.Mirror{Path: filepath.Join(s.job.Repo.Output, MirrorDir), Git: s.git}
			if _, _, err := m.Sync(s.t.Context(), s.src); err != nil {
				s.t.Fatal(err)
			}
			s.inSrc("reset", "--quiet", "--hard", "HEAD~1")
			s.inSrc("switch", "--quiet", "--detach")
		}, Unchanged, 0},
		{"HEAD detached, and no mirror", func(s scene) {
			s.backUp()
			s.inSrc("switch", "--quiet", "--detach", "feature")
			s.deleteMirror()
		}, Created, 0},
		{"HEAD detached, and the mirror's branch deleted", func(s scene) { // no HEAD
			s.backUp()
			s.inSrc("switch", "--quiet", "--detach")
			s.inSrc("branch", "-D", "main")
			s.backUp()
		}, Unchanged, 0},
		{"HEAD on a branch that doesn't exist", func(s scene) { s.backUp(); s.inSrc("symbolic-ref", "HEAD", "refs/heads/none") }, Unchanged, 0},
		{"HEAD on a branch that upstream hides", func(s scene) {
			s.inSrc("config", "uploadpack.hideRefs", "refs/heads/feature")
			s.backUp()
			s.inSrc("switch", "--quiet", "feature")
		}, Unchanged, 0},
		{"HEAD on a review ref", func(s scene) {
			s.inSrc("update-ref", "refs/pull/1/head", "feature")
			s.inSrc("symbolic-ref", "HEAD", "refs/pull/1/head")
			s.backUp()
			s.inSrc("update-ref", "refs/pull/1/head", "main")
		}, Unchanged, 0},

		{"empty upstream", func(s scene) { s.deleteRefs() }, Empty, 0},
		{"emptied upstream", func(s scene) {
			s.threeSnapshots()
			s.deleteRefs()
			s.job.Repo.Retention = 1
		}, Empty, 0},
		{"only review refs", func(s scene) {
			s.backUp()
			for _, name := range reviewNames {
				s.inSrc("update-ref", name, "HEAD")
			}
			s.deleteRefs(reviewNames...)
		}, Empty, 0},
		{"a review ref changed", func(s scene) {
			s.inSrc("update-ref", "refs/pull/1/head", "main")
			s.backUp()
			s.inSrc("update-ref", "refs/pull/1/head", "feature")
		}, Unchanged, 0},
		{"a review ref changed, with pull_requests", func(s scene) {
			s.job.Repo.PullRequests = true
			s.inSrc("update-ref", "refs/pull/1/head", "main")
			s.backUp()
			s.inSrc("update-ref", "refs/pull/1/head", "feature")
		}, Created, 0},
		{"pull_requests turned on", func(s scene) {
			s.inSrc("update-ref", "refs/pull/1/head", "main")
			s.backUp()
			s.job.Repo.PullRequests = true
		}, Created, 0},

		{"no mirror", func(s scene) { s.backUp(); s.deleteMirror() }, Unchanged, 0},
		{"the input changed", func(s scene) {
			s.backUp()
			other := filepath.Join(s.t.TempDir(), "other.git")
			gittest.Git(s.t, s.git, "", "clone", "--quiet", "--mirror", s.src, other)
			s.commit() // only in the old one
			s.job.Repo.Input = other
		}, Unchanged, 0},
		{"unreadable newest snapshot", func(s scene) { s.backUp(); s.damageNewest(0) }, Created, 0},
		// In the pack, before its checksum.
		{"damaged newest snapshot", func(s scene) { s.backUp(); s.damageNewest(-30) }, Created, 0},
		{"leftovers of a killed run", func(s scene) {
			s.backUp()
			leftover := filepath.Join(s.job.Repo.Output, SnapshotsDir, ".20261101T220000.000Z.bundle.tmp")
			if err := os.WriteFile(leftover, nil, 0o644); err != nil {
				s.t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(s.job.Repo.Output, TestRestoreDir), 0o755); err != nil {
				s.t.Fatal(err)
			}
			s.gitLock(s.t, "packed-refs.lock", time.Hour)
		}, Unchanged, 0},

		{"retention lowered", func(s scene) { s.threeSnapshots(); s.job.Repo.Retention = 2 }, Unchanged, 1},
		{"retention lowered, and a change", func(s scene) {
			s.threeSnapshots()
			s.commit()
			s.job.Repo.Retention = 2
		}, Created, 2},
		{"retention 1, and a change", func(s scene) {
			s.threeSnapshots()
			s.commit()
			s.job.Repo.Retention = 1
		}, Created, 3},
		{"retention not reached", func(s scene) {
			s.threeSnapshots()
			s.commit()
			s.job.Repo.Retention = 4
		}, Created, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			tt.setup(scene{e, t})
			e.log.Reset()
			want := tt.want
			if want == Created {
				want = WouldCreate
			}
			predicted := e.dryRun(t, want)
			dryRunLog := e.log.String()
			e.log.Reset()
			got := e.run(t, tt.want)
			if !slices.Equal(predicted.WouldPrune, got.Pruned) {
				t.Errorf("the dry run said %q would be deleted, and the run deleted %q", predicted.WouldPrune, got.Pruned)
			}
			if len(got.Pruned) != tt.pruned {
				t.Errorf("the run deleted %q, want %d snapshots", got.Pruned, tt.pruned)
			}
			// Both warn about the same things.
			for _, about := range []string{"the input changed", "upstream has no refs", "upstream has only", "can't read the newest snapshot", "the newest snapshot is damaged"} {
				if strings.Contains(e.log.String(), about) != strings.Contains(dryRunLog, about) {
					t.Errorf("the dry run warned:\n%s\nthe run:\n%s", dryRunLog, e.log)
				}
			}
		})
	}
}

// A dry run never locks the output: a scheduled run at the same time would be
// skipped.
func TestDryRunTakesNoLock(t *testing.T) {
	e := newEnv(t)
	e.run(t, Created)
	lockOutput = func(string) (func(), error) {
		t.Error("the dry run locked the output")
		return func() {}, nil
	}
	t.Cleanup(func() { lockOutput = lock })
	e.dryRun(t, Unchanged)
}

func TestDryRunFails(t *testing.T) {
	t.Run("the new input is wrong", func(t *testing.T) {
		e := newEnv(t)
		e.run(t, Created)
		gittest.Git(t, e.git, filepath.Join(e.job.Repo.Output, MirrorDir), "remote", "set-url", "origin", "https://me:hunter2@example.com/a.git")
		before := listing(t, e.job.Repo.Output)
		e.job.Repo.Input = filepath.Join(t.TempDir(), "missing")
		if res, err := e.job.DryRun(t.Context()); err == nil || !strings.HasPrefix(err.Error(), "list upstream's refs: git ") {
			t.Errorf("DryRun = %+v, %v; want git's error", res, err)
		}
		if want := `msg="the input changed: a backup would point the mirror at it" was=https://xxxxx@example.com/a.git`; !strings.Contains(e.log.String(), want) {
			t.Errorf("logs lack %q:\n%s", want, e.log)
		}
		if after := listing(t, e.job.Repo.Output); after != before {
			t.Errorf("the dry run changed the output from\n%s\nto\n%s", before, after)
		}
	})
	t.Run("the output is a file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows says that nothing exists in a file read as a directory")
		}
		e := newEnv(t)
		if err := os.WriteFile(e.job.Repo.Output, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if res, err := e.job.DryRun(t.Context()); err == nil || !strings.HasPrefix(err.Error(), "read the mirror: stat ") {
			t.Errorf("DryRun = %+v, %v; want an error about the output", res, err)
		}
	})
	t.Run("the mirror isn't a repository", func(t *testing.T) {
		e := newEnv(t)
		e.run(t, Created)
		if err := os.Remove(filepath.Join(e.job.Repo.Output, MirrorDir, "HEAD")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.job.Run(t.Context()); err == nil {
			t.Fatal("Run succeeded")
		}
		if res, err := e.job.DryRun(t.Context()); err == nil || !strings.HasPrefix(err.Error(), "read the mirror: git ") {
			t.Errorf("DryRun = %+v, %v; want an error about the mirror, as for Run", res, err)
		}
	})
	t.Run("the snapshots can't be listed", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows says that a file read as a directory doesn't exist")
		}
		e := newEnv(t)
		if err := os.Mkdir(e.job.Repo.Output, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(e.job.Repo.Output, SnapshotsDir), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if res, err := e.job.DryRun(t.Context()); err == nil {
			t.Errorf("DryRun = %+v, want an error", res)
		}
	})
}

// The repository's timeout, if any, covers a dry run too.
func TestDryRunTimeout(t *testing.T) {
	e := newEnv(t)
	hang := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer hang.Close()
	e.job.Repo.Input = hang.URL + "/repo.git"
	e.job.Repo.Timeout = time.Second
	if res, err := e.job.DryRun(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("DryRun = %+v, %v; want the timeout", res, err)
	}
	e.job.Repo.Input, e.job.Repo.Timeout = e.src, 0
	e.dryRun(t, WouldCreate)
}

// Stopped while it reads the newest snapshot, a dry run doesn't take it for a
// damaged one.
func TestDryRunStoppedAtNewestSnapshot(t *testing.T) {
	e := newEnv(t)
	e.run(t, Created)
	if res, err := e.job.DryRun(e.stopAtNewestSnapshot(t)); !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "check the newest snapshot: ") {
		t.Errorf("DryRun = %+v, %v; want the cancellation at the newest snapshot", res, err)
	}
	if e.log.Len() != 0 {
		t.Errorf("unexpected warnings:\n%s", e.log)
	}
}
