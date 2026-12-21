package mirror

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alexycodes/go-git-em/internal/gitcmd"
	"github.com/alexycodes/go-git-em/internal/gittest"
)

// setup returns a fixture repository and a Mirror of it that doesn't exist yet.
func setup(t *testing.T) (git *gitcmd.Runner, src string, m *Mirror) {
	t.Helper()
	git = gittest.Runner(t)
	dir := t.TempDir()
	src = filepath.Join(dir, "src")
	gittest.Fixture(t, git, src)
	return git, src, &Mirror{Path: filepath.Join(dir, "out", "mirror.git"), Git: git}
}

func mustSync(t *testing.T, m *Mirror, input string) (oldURL string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(m.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	_, oldURL, err := m.Sync(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	return oldURL
}

func fingerprint(t *testing.T, m *Mirror) []string {
	t.Helper()
	refs, err := m.Fingerprint(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return refs
}

func TestSyncClones(t *testing.T) {
	git, src, m := setup(t)
	if oldURL := mustSync(t, m, src); oldURL != "" {
		t.Errorf("first Sync: old URL = %q, want none", oldURL)
	}
	if bare := gittest.Git(t, git, m.Path, "rev-parse", "--is-bare-repository"); bare != "true" {
		t.Errorf("the mirror isn't bare")
	}
	if got, want := fingerprint(t, m), gittest.Refs(t, git, src); !slices.Equal(got, want) {
		t.Errorf("Fingerprint =\n%q\nwant the source's refs\n%q", got, want)
	}
	if _, err := os.Stat(m.Path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("mirror.git.tmp is left over: %v", err)
	}

	// No object file is shared with the source through a hard link.
	srcFiles := files(t, filepath.Join(src, ".git", "objects"))
	for _, f := range files(t, filepath.Join(m.Path, "objects")) {
		for _, s := range srcFiles {
			if os.SameFile(f, s) {
				t.Errorf("the mirror shares a file with the source")
			}
		}
	}
}

func files(t *testing.T, dir string) []fs.FileInfo {
	t.Helper()
	var infos []fs.FileInfo
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		infos = append(infos, info)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return infos
}

func TestSyncFollowsUpstream(t *testing.T) {
	git, src, m := setup(t)
	mustSync(t, m, src)

	// A new commit, a rewritten branch, a deleted branch and tag, a new tag.
	gittest.Commit(t, git, src, "two", map[string]string{"README": "hello again\n"})
	gittest.Git(t, git, src, "switch", "--quiet", "feature")
	gittest.Git(t, git, src, "reset", "--quiet", "--hard", "HEAD~1")
	gittest.Commit(t, git, src, "rewritten", map[string]string{"other.txt": "x\n"})
	gittest.Git(t, git, src, "switch", "--quiet", "main")
	gittest.Git(t, git, src, "branch", "--delete", "--force", "same-tip")
	gittest.Git(t, git, src, "tag", "--delete", "light")
	gittest.Git(t, git, src, "tag", "v2")

	if oldURL := mustSync(t, m, src); oldURL != "" {
		t.Errorf("old URL = %q, want none", oldURL)
	}
	if got, want := fingerprint(t, m), gittest.Refs(t, git, src); !slices.Equal(got, want) {
		t.Errorf("Fingerprint =\n%q\nwant the source's refs\n%q", got, want)
	}
}

func TestSyncNewURL(t *testing.T) {
	git, src, m := setup(t)
	mustSync(t, m, src)
	other := filepath.Join(t.TempDir(), "other.git")
	gittest.Git(t, git, "", "clone", "--quiet", "--bare", src, other)
	gittest.Commit(t, git, src, "only in src", nil)

	if oldURL := mustSync(t, m, other); oldURL != src {
		t.Errorf("old URL = %q, want %q", oldURL, src)
	}
	if url := gittest.Git(t, git, m.Path, "config", "--get", "remote.origin.url"); url != other {
		t.Errorf("origin = %q, want %q", url, other)
	}
	if got, want := fingerprint(t, m), gittest.Refs(t, git, other); !slices.Equal(got, want) {
		t.Errorf("Fingerprint =\n%q\nwant the new input's refs\n%q", got, want)
	}
	if oldURL := mustSync(t, m, other); oldURL != "" {
		t.Errorf("again: old URL = %q, want none", oldURL)
	}
}

func TestSyncLeftoverClone(t *testing.T) {
	git, src, m := setup(t)
	if err := os.MkdirAll(m.Path+".tmp/objects", 0o755); err != nil {
		t.Fatal(err)
	}
	mustSync(t, m, src)
	if _, err := os.Stat(m.Path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("mirror.git.tmp is left over: %v", err)
	}
	if got, want := fingerprint(t, m), gittest.Refs(t, git, src); !slices.Equal(got, want) {
		t.Errorf("Fingerprint =\n%q\nwant\n%q", got, want)
	}
}

func TestSyncFailedClone(t *testing.T) {
	_, src, m := setup(t)
	if err := os.MkdirAll(filepath.Dir(m.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Sync(t.Context(), src+"-missing"); err == nil {
		t.Fatal("Sync of a missing input succeeded")
	}
	for _, path := range []string{m.Path, m.Path + ".tmp"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s exists after a failed clone: %v", filepath.Base(path), err)
		}
	}
}

func TestEmptyUpstream(t *testing.T) {
	git, _, m := setup(t)
	empty := filepath.Join(t.TempDir(), "empty.git")
	gittest.Git(t, git, "", "init", "--quiet", "--bare", empty)
	mustSync(t, m, empty)
	if refs := fingerprint(t, m); len(refs) != 0 {
		t.Errorf("Fingerprint = %q, want none", refs)
	}
	if lfs, err := m.UsesLFS(t.Context()); err != nil || lfs {
		t.Errorf("UsesLFS without a commit = %v, %v; want false", lfs, err)
	}
}

func TestUsesLFS(t *testing.T) {
	git, src, m := setup(t)
	mustSync(t, m, src)
	if lfs, err := m.UsesLFS(t.Context()); err != nil || lfs {
		t.Errorf("UsesLFS without .gitattributes = %v, %v; want false", lfs, err)
	}

	gittest.Commit(t, git, src, "attributes", map[string]string{".gitattributes": "*.txt text\n"})
	mustSync(t, m, src)
	if lfs, err := m.UsesLFS(t.Context()); err != nil || lfs {
		t.Errorf("UsesLFS without LFS = %v, %v; want false", lfs, err)
	}

	gittest.Commit(t, git, src, "lfs", map[string]string{".gitattributes": "*.txt text\n*.bin filter=lfs diff=lfs merge=lfs -text\n"})
	mustSync(t, m, src)
	if lfs, err := m.UsesLFS(t.Context()); err != nil || !lfs {
		t.Errorf("UsesLFS = %v, %v; want true", lfs, err)
	}
}

// git's background maintenance would escape the run's process group and
// timeout, so fetch and gc must keep it in the foreground.
func TestNoBackgroundMaintenance(t *testing.T) {
	git, src, m := setup(t)
	log := filepath.Join(t.TempDir(), "args")
	m.Git = gittest.FakeGit(t, git.Env, `echo "$@" >> '`+log+`'
exec "$GIT" "$@"`)

	mustSync(t, m, src) // clone
	mustSync(t, m, src) // fetch
	if err := m.Housekeep(t.Context()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"fetch --prune --quiet --no-auto-maintenance origin",
		"-c gc.autoDetach=false gc --auto --quiet",
	} {
		if !strings.Contains(string(data), want+"\n") {
			t.Errorf("git didn't run %q; it ran:\n%s", want, data)
		}
	}
}

func TestFollowHead(t *testing.T) {
	// An upstream that is itself a clone also has refs/remotes/origin/HEAD,
	// which mustn't be taken for its HEAD.
	for _, cloned := range []bool{false, true} {
		t.Run(fmt.Sprintf("cloned upstream %v", cloned), func(t *testing.T) {
			git, src, m := setup(t)
			if cloned {
				clone := filepath.Join(t.TempDir(), "clone")
				gittest.Git(t, git, "", "clone", "--quiet", src, clone)
				src = clone
			}
			follow := func() string {
				t.Helper()
				mustSync(t, m, src)
				if err := m.FollowHead(t.Context()); err != nil {
					t.Fatal(err)
				}
				return gittest.Git(t, git, m.Path, "symbolic-ref", "HEAD")
			}
			follow()

			// Upstream renames its default branch...
			gittest.Git(t, git, src, "branch", "--move", "main", "trunk")
			if got := follow(); got != "refs/heads/trunk" {
				t.Errorf("after a rename: HEAD = %s, want refs/heads/trunk", got)
			}
			// ...then makes another existing branch the default.
			gittest.Git(t, git, src, "switch", "--quiet", "--create", "other")
			if got := follow(); got != "refs/heads/other" {
				t.Errorf("after a switch: HEAD = %s, want refs/heads/other", got)
			}
		})
	}
}

// A mirror that isn't a repository any more must fail, rather than let git
// find and change whatever repository contains the output.
func TestDamagedMirrorInsideRepository(t *testing.T) {
	git := gittest.Runner(t)
	parent := filepath.Join(t.TempDir(), "parent")
	gittest.Git(t, git, "", "init", "--quiet", parent)
	gittest.Git(t, git, parent, "remote", "add", "origin", "https://example.invalid/parent.git")
	m := &Mirror{Path: filepath.Join(parent, "out", "mirror.git"), Git: git}
	if err := os.MkdirAll(m.Path, 0o755); err != nil { // empty: not a repository
		t.Fatal(err)
	}

	if _, _, err := m.Sync(t.Context(), filepath.Join(t.TempDir(), "src")); err == nil {
		t.Error("Sync of a damaged mirror succeeded")
	}
	if _, err := m.Fingerprint(t.Context()); err == nil {
		t.Error("Fingerprint of a damaged mirror succeeded")
	}
	if err := m.Housekeep(t.Context()); err == nil {
		t.Error("Housekeep of a damaged mirror succeeded")
	}
	if url := gittest.Git(t, git, parent, "config", "--get", "remote.origin.url"); url != "https://example.invalid/parent.git" {
		t.Errorf("the parent repository's origin became %q", url)
	}
}

// A damaged object is an error, not "no LFS".
func TestUsesLFSDamaged(t *testing.T) {
	git := gittest.Runner(t)
	src := filepath.Join(t.TempDir(), "src")
	gittest.Git(t, git, "", "init", "--quiet", src)
	gittest.Commit(t, git, src, "lfs", map[string]string{".gitattributes": "*.bin filter=lfs\n"})
	oid := gittest.Git(t, git, src, "rev-parse", "HEAD:.gitattributes")
	if err := os.Remove(filepath.Join(src, ".git", "objects", oid[:2], oid[2:])); err != nil {
		t.Fatal(err)
	}
	m := &Mirror{Path: filepath.Join(src, ".git"), Git: git}
	if lfs, err := m.UsesLFS(t.Context()); err == nil {
		t.Errorf("UsesLFS = %v, nil; want an error", lfs)
	}
}

func TestUsesLFSParsing(t *testing.T) {
	tests := map[string]bool{
		"*.bin filter=lfs diff=lfs merge=lfs -text\n": true,
		"*.txt text\n*.psd   filter=lfs\n":            true,
		"# *.psd filter=lfs\n":                        false, // a comment
		"*.bin filter=lfs-custom\n":                   false,
		"filter=lfs\n":                                false, // a pattern with no attributes
		"":                                            false,
	}
	for attributes, want := range tests {
		if got := usesLFS(attributes); got != want {
			t.Errorf("usesLFS(%q) = %v, want %v", attributes, got, want)
		}
	}
}

// A damaged tree is an error too, not "no LFS".
func TestUsesLFSDamagedTree(t *testing.T) {
	git := gittest.Runner(t)
	src := filepath.Join(t.TempDir(), "src")
	gittest.Git(t, git, "", "init", "--quiet", src)
	gittest.Commit(t, git, src, "lfs", map[string]string{".gitattributes": "*.bin filter=lfs\n"})
	tree := gittest.Git(t, git, src, "rev-parse", "HEAD^{tree}")
	if err := os.Remove(filepath.Join(src, ".git", "objects", tree[:2], tree[2:])); err != nil {
		t.Fatal(err)
	}
	m := &Mirror{Path: filepath.Join(src, ".git"), Git: git}
	if lfs, err := m.UsesLFS(t.Context()); err == nil {
		t.Errorf("UsesLFS = %v, nil; want an error", lfs)
	}
}

func TestVerify(t *testing.T) {
	// A loose object's name is its hash, in the repository's object format.
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			git := gittest.Runner(t)
			dir := t.TempDir()
			src := filepath.Join(dir, "src")
			gittest.Git(t, git, "", "init", "--quiet", "--object-format="+format, src)
			gittest.Commit(t, git, src, "first", map[string]string{"README": "hello\n"})
			m := &Mirror{Path: filepath.Join(dir, "out", "mirror.git"), Git: git}
			mustSync(t, m, src)
			// A fetch of a few objects leaves them loose.
			gittest.Commit(t, git, src, "loose", map[string]string{"loose.txt": "a loose blob\n"})
			mustSync(t, m, src)
			if format == "sha256" { // a SHA-1 repository doesn't set it
				if got := gittest.Git(t, git, m.Path, "config", "extensions.objectFormat"); got != format {
					t.Fatalf("the mirror's object format is %q, want %s", got, format)
				}
			}
			looseFile := func(object string) string {
				id := gittest.Git(t, git, m.Path, "rev-parse", object)
				return filepath.Join(m.Path, "objects", id[:2], id[2:])
			}
			blob, commit := looseFile("HEAD:loose.txt"), looseFile("HEAD")
			original, err := os.ReadFile(blob)
			if err != nil {
				t.Fatalf("the fetched blob isn't loose: %v", err)
			}
			commitData, err := os.ReadFile(commit)
			if err != nil {
				t.Fatal(err)
			}
			// Where git writes an object before renaming it into place: a killed
			// git leaves it there, half written.
			tmp := filepath.Join(filepath.Dir(blob), "tmp_obj_a1B2c3")
			if err := os.WriteFile(tmp, []byte("not zlib"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := m.Verify(t.Context()); err != nil {
				t.Fatalf("intact mirror: %v", err)
			}

			for name, data := range map[string][]byte{
				"garbage":               []byte("not zlib"),
				"another object's data": commitData, // inflates, but hashes to the commit's name
			} {
				if err := os.Chmod(blob, 0o644); err != nil { // git writes objects read-only
					t.Fatal(err)
				}
				if err := os.WriteFile(blob, data, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := m.Verify(t.Context()); !errors.Is(err, ErrDamaged) {
					t.Errorf("%s: Verify = %v, want ErrDamaged", name, err)
				}
			}
			if err := os.WriteFile(blob, original, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := m.Verify(t.Context()); err != nil {
				t.Fatalf("restored: %v", err)
			}

			// Damage in a pack is git's to report.
			if err := gittest.DamageObject(t.Context(), git, m.Path, "HEAD~1:README"); err != nil {
				t.Fatal(err)
			}
			if err := m.Verify(t.Context()); gitcmd.ExitCode(err) <= 0 {
				t.Errorf("damaged pack: Verify = %v, want git's exit status", err)
			}
		})
	}
}

// Stopped, Verify gives up between loose objects, not only in git.
func TestVerifyCancelled(t *testing.T) {
	git, src, _ := setup(t)
	m := &Mirror{Path: filepath.Join(src, ".git"), Git: git} // only loose objects
	if err := m.Verify(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.Verify(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Verify = %v, want context.Canceled", err)
	}
}

// A loose object that can't be read isn't a damaged one, which would tell
// the user to delete the mirror.
func TestCheckLooseUnreadable(t *testing.T) {
	dir := t.TempDir()
	name := strings.Repeat("ab", 20)
	for what, path := range map[string]string{
		"gone":            filepath.Join(dir, "gone"),
		"fails when read": dir,
	} {
		if err := checkLoose(path, name); err == nil || errors.Is(err, ErrDamaged) {
			t.Errorf("%s: checkLoose = %v, want an error other than ErrDamaged", what, err)
		}
	}
}

// When git itself fails, the caller hears of it: it isn't taken for a missing
// branch or a repository without LFS, and the old URL isn't reported as
// replaced.
func TestGitFails(t *testing.T) {
	git, src, m := setup(t)
	mustSync(t, m, src)
	failing := func(command string) *Mirror {
		return &Mirror{Path: m.Path, Git: gittest.FakeGit(t, git.Env, `if [ "$2 $3" = "`+command+`" ]; then echo "fatal: simulated" >&2; exit 128; fi
exec "$GIT" "$@"`)}
	}
	if _, oldURL, err := failing("remote set-url").Sync(t.Context(), src+"-moved"); gitcmd.ExitCode(err) != 128 || oldURL != "" {
		t.Errorf("Sync = %q, %v; want no old URL and git's error", oldURL, err)
	}
	if err := failing("show-ref --verify").FollowHead(t.Context()); gitcmd.ExitCode(err) != 128 {
		t.Errorf("FollowHead = %v, want git's error", err)
	}
	if lfs, err := failing("rev-parse --verify").UsesLFS(t.Context()); gitcmd.ExitCode(err) != 128 {
		t.Errorf("UsesLFS = %v, %v; want git's error", lfs, err)
	}
}

// Where the mirror should go is inside a file.
func TestSyncInsideAFile(t *testing.T) {
	_, src, m := setup(t)
	m.Path = filepath.Join(src, "README", "mirror.git")
	if _, _, err := m.Sync(t.Context(), src); err == nil {
		t.Error("Sync succeeded")
	}
}

func TestSyncReportsClone(t *testing.T) {
	_, src, m := setup(t)
	if err := os.MkdirAll(filepath.Dir(m.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, false} {
		cloned, _, err := m.Sync(t.Context(), src)
		if err != nil || cloned != want {
			t.Errorf("Sync %d: cloned = %v, %v; want %v", i+1, cloned, err, want)
		}
	}
}

// Upstream can switch to a branch it created after the fetch: HEAD waits for
// the next run rather than point at a branch the mirror doesn't have.
func TestFollowHeadUnfetchedBranch(t *testing.T) {
	git, src, m := setup(t)
	mustSync(t, m, src)
	gittest.Git(t, git, src, "switch", "--quiet", "--create", "brand-new")
	if err := m.FollowHead(t.Context()); err != nil { // no fetch since
		t.Fatal(err)
	}
	if head := gittest.Git(t, git, m.Path, "symbolic-ref", "HEAD"); head != "refs/heads/main" {
		t.Errorf("HEAD = %s, want it unchanged", head)
	}
}

func TestRemoveStaleLocks(t *testing.T) {
	m := &Mirror{Path: filepath.Join(t.TempDir(), "mirror.git")}
	if removed, err := m.RemoveStaleLocks(time.Now()); err != nil || removed != nil {
		t.Errorf("without a mirror: RemoveStaleLocks = %q, %v; want nothing", removed, err)
	}

	old := time.Now().Add(-time.Hour)
	writeAged(t, m.Path, "packed-refs.lock", "", old)
	writeAged(t, m.Path, "refs/heads/main.lock", "", old)
	writeAged(t, m.Path, "refs/heads/main", "", old)                                  // not a lock
	writeAged(t, m.Path, "HEAD.lock", "", time.Now())                                 // too recent: a running git's
	writeAged(t, m.Path, "objects/pack/pack-1.keep", "fetch-pack 123 on host\n", old) // a killed fetch's
	writeAged(t, m.Path, "objects/pack/pack-2.keep", "keep this one\n", old)          // someone's
	writeAged(t, m.Path, "objects/ab/cdef.lock", "", old)                             // loose objects, not looked at
	if err := os.Mkdir(filepath.Join(m.Path, "dir.lock"), 0o755); err != nil {        // not a file
		t.Fatal(err)
	}

	removed, err := m.RemoveStaleLocks(time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"objects/pack/pack-1.keep", "packed-refs.lock", "refs/heads/main.lock"}; !slices.Equal(removed, want) {
		t.Errorf("removed %q, want %q", removed, want)
	}
	for _, name := range []string{"refs/heads/main", "HEAD.lock", "objects/pack/pack-2.keep", "objects/ab/cdef.lock", "dir.lock"} {
		if _, err := os.Stat(filepath.Join(m.Path, filepath.FromSlash(name))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A directory that can't be read doesn't keep the locks elsewhere from going.
func TestRemoveStaleLocksCarriesOn(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs Unix permissions that bind")
	}
	m := &Mirror{Path: filepath.Join(t.TempDir(), "mirror.git")}
	hooks := filepath.Join(m.Path, "hooks") // sorts before the lock file
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	writeAged(t, m.Path, "packed-refs.lock", "", time.Now().Add(-time.Hour))
	if err := os.Chmod(hooks, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hooks, 0o755) })

	removed, err := m.RemoveStaleLocks(time.Now())
	if err == nil || !slices.Equal(removed, []string{"packed-refs.lock"}) {
		t.Errorf("RemoveStaleLocks = %q, %v; want packed-refs.lock removed and an error", removed, err)
	}
}

// writeAged writes content to name under dir, last changed at mtime.
func writeAged(t *testing.T, dir, name, content string, mtime time.Time) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}
