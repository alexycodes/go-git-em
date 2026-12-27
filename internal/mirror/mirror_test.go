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

// The user's git config can name a clone's remote something other than origin.
func TestSyncRemoteName(t *testing.T) {
	git, src, m := setup(t)
	gittest.Git(t, git, "", "config", "--global", "clone.defaultRemoteName", "upstream")
	mustSync(t, m, src)
	gittest.Commit(t, git, src, "two", nil)
	mustSync(t, m, src)
	if got, want := fingerprint(t, m), gittest.Refs(t, git, src); !slices.Equal(got, want) {
		t.Errorf("Fingerprint =\n%q\nwant the source's refs\n%q", got, want)
	}
}

func TestSyncPathEndingInSpace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows drops a space at the end of a file name")
	}
	_, src, m := setup(t)
	if err := os.Rename(src, src+" "); err != nil {
		t.Fatal(err)
	}
	mustSync(t, m, src+" ")
	if oldURL := mustSync(t, m, src+" "); oldURL != "" {
		t.Errorf("old URL = %q, want none", oldURL)
	}
}

// A mirror is never made of a shallow clone, and one that exists isn't updated
// from it: either way, the snapshots would lack part of the history.
func TestSyncShallow(t *testing.T) {
	git, src, m := setup(t)
	shallow := filepath.Join(t.TempDir(), "shallow")
	gittest.Git(t, git, "", "clone", "--quiet", "--no-local", "--depth", "1", src, shallow)

	missing := &Mirror{Path: filepath.Join(t.TempDir(), "mirror.git"), Git: git}
	if _, _, err := missing.Sync(t.Context(), shallow); !errors.Is(err, errShallow) {
		t.Errorf("first Sync = %v, want errShallow", err)
	}
	for _, path := range []string{missing.Path, missing.Path + ".tmp"} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s exists after a failed clone: %v", filepath.Base(path), err)
		}
	}

	mustSync(t, m, src)
	before := fingerprint(t, m)
	gittest.Commit(t, git, src, "cut off", nil)
	gittest.Commit(t, git, src, "tip", nil)
	gittest.Git(t, git, shallow, "fetch", "--quiet", "--depth", "1")
	gittest.Git(t, git, shallow, "reset", "--quiet", "--hard", "origin/main")
	log := filepath.Join(t.TempDir(), "args")
	m.Git = gittest.FakeGit(t, git.Env, `echo "$@" >> '`+log+`'
exec "$GIT" "$@"`)
	if _, _, err := m.Sync(t.Context(), shallow); !errors.Is(err, errShallow) {
		t.Errorf("Sync = %v, want errShallow", err)
	}
	// Each fetch stores its objects all the same.
	if args, err := os.ReadFile(log); err != nil || !strings.Contains(string(args), " gc --auto ") {
		t.Errorf("no gc after the fetch: %v\n%s", err, args)
	}
	if out := gittest.Git(t, git, m.Path, "rev-parse", "--is-shallow-repository"); out != "false" {
		t.Errorf("the mirror is shallow")
	}
	if main := gittest.Git(t, git, m.Path, "rev-parse", "main"); !slices.Contains(before, main+" refs/heads/main") {
		t.Errorf("main = %s, want it as before: %q", main, before)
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
// timeout, so fetch and gc must keep it in the foreground. Fetch must also leave
// HEAD alone, which git before 2.48 does anyway.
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
		"-c remote.origin.followRemoteHEAD=never fetch --prune --quiet --no-auto-maintenance origin",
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

func TestHeadBranch(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef01234567"
	for name, tt := range map[string]struct{ lsRemote, want string }{
		"on a branch":  {"ref: refs/heads/main\tHEAD\n" + id + "\tHEAD\n" + id + "\trefs/heads/main\n", "refs/heads/main"},
		"on a tag":     {"ref: refs/tags/v1\tHEAD\n" + id + "\tHEAD\n", ""},
		"detached":     {id + "\tHEAD\n" + id + "\trefs/heads/main\n", ""},
		"another HEAD": {id + "\tHEAD\nref: refs/heads/main\trefs/x/HEAD\n" + id + "\trefs/x/HEAD\n", ""},
		"empty":        {"", ""},
	} {
		if got := headBranch([]byte(tt.lsRemote)); got != tt.want {
			t.Errorf("%s: headBranch = %q, want %q", name, got, tt.want)
		}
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

// Objects that are gone count as damage, although what is left is intact.
func TestVerifyMissing(t *testing.T) {
	for name, lost := range map[string]string{
		"packs":                         "pack/*",
		"pack indexes":                  "pack/*.idx",
		"a loose blob":                  "HEAD:loose.txt",
		"a commit, in the commit graph": "HEAD",
		"a branch's commit":             "side",
		"a blob behind a replace ref":   "HEAD~2:replaced.txt",
	} {
		t.Run(name, func(t *testing.T) {
			git, src, m := setup(t)
			git.Env = append(git.Env, "GIT_REF_PARANOIA=0") // the default before git 2.34
			mustSync(t, m, src)                             // one pack
			gittest.Commit(t, git, src, "replaced", map[string]string{"replaced.txt": "an old blob\n"})
			if err := os.Remove(filepath.Join(src, "replaced.txt")); err != nil {
				t.Fatal(err)
			}
			gittest.Commit(t, git, src, "loose", map[string]string{"loose.txt": "a loose blob\n"})
			gittest.Commit(t, git, src, "no new tree", nil)
			gittest.Git(t, git, src, "switch", "--quiet", "--create", "side")
			gittest.Commit(t, git, src, "side", nil)
			mustSync(t, m, src) // and loose objects
			gittest.Git(t, git, m.Path, "commit-graph", "write", "--reachable")
			gittest.Git(t, git, m.Path, "replace", "HEAD~2", "HEAD~3") // after the graph, which git doesn't write with one
			if err := m.Verify(t.Context()); err != nil {
				t.Fatalf("intact mirror: %v", err)
			}

			pattern := lost
			if !strings.HasPrefix(lost, "pack/") {
				id := gittest.Git(t, git, m.Path, "--no-replace-objects", "rev-parse", lost)
				pattern = id[:2] + "/" + id[2:]
			}
			paths, err := filepath.Glob(filepath.Join(m.Path, "objects", filepath.FromSlash(pattern)))
			if err != nil || len(paths) == 0 {
				t.Fatalf("nothing matches %s: %v", pattern, err)
			}
			for _, path := range paths {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.Verify(t.Context()); gitcmd.ExitCode(err) <= 0 {
				t.Errorf("Verify = %v, want git's exit status", err)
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

// Upstream gives the refs that a Sync then brings, without a mirror and with
// one, which it leaves alone. An annotated tag has one line, as in the
// fingerprint.
func TestUpstream(t *testing.T) {
	git, src, m := setup(t)
	upstream := func() []string {
		t.Helper()
		refs, oldURL, err := m.Upstream(t.Context(), src)
		if err != nil || oldURL != "" {
			t.Fatalf("Upstream: old URL %q, %v", oldURL, err)
		}
		return refs
	}
	want := upstream()
	if _, err := os.Stat(filepath.Dir(m.Path)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Upstream created the output: %v", err)
	}
	mustSync(t, m, src)
	if got := fingerprint(t, m); !slices.Equal(got, want) {
		t.Errorf("the clone has\n%q\nUpstream said\n%q", got, want)
	}

	gittest.Commit(t, git, src, "two", nil)
	gittest.Git(t, git, src, "tag", "--delete", "light")
	before := fingerprint(t, m)
	want = upstream()
	if got := fingerprint(t, m); !slices.Equal(got, before) {
		t.Errorf("Upstream changed the mirror's refs from\n%q\nto\n%q", before, got)
	}
	mustSync(t, m, src)
	if got := fingerprint(t, m); !slices.Equal(got, want) {
		t.Errorf("the fetch brought\n%q\nUpstream said\n%q", got, want)
	}
}

// Without a mirror, the config of a repository around the current directory
// doesn't count, as it doesn't for the clone that follows.
func TestUpstreamInsideRepository(t *testing.T) {
	git, src, m := setup(t)
	around := filepath.Join(t.TempDir(), "around")
	gittest.Git(t, git, "", "init", "--quiet", around)
	gittest.Git(t, git, around, "config", "url."+filepath.Join(around, "nowhere")+".insteadOf", src)
	t.Chdir(around)
	if _, err := git.Run(t.Context(), "", "ls-remote", src); err == nil {
		t.Fatal("the test's insteadOf has no effect")
	}
	if refs, _, err := m.Upstream(t.Context(), src); err != nil || !slices.Equal(refs, gittest.Refs(t, git, src)) {
		t.Errorf("Upstream = %q, %v; want the source's refs", refs, err)
	}
}

// The user's config can hold settings for some URLs or directories only, such
// as a work account's ssh key. They count before the first clone, when the
// output doesn't exist, as they do for the clone.
func TestUpstreamConditionalConfig(t *testing.T) {
	for _, condition := range []string{"hasconfig:remote.*.url:https://work.example.invalid/**", "gitdir:"} {
		t.Run(condition, func(t *testing.T) {
			git, src, m := setup(t)
			parent := filepath.Dir(filepath.Dir(m.Path)) // the output's
			if condition == "gitdir:" {
				condition += filepath.Base(parent) + "/"
			}
			const input = "https://work.example.invalid/repo.git"
			include := filepath.Join(t.TempDir(), "work")
			gittest.Git(t, git, "", "config", "--file", include, "url."+src+".insteadOf", input)
			gittest.Git(t, git, "", "config", "--global", "includeIf."+condition+".path", include)
			if _, err := git.Run(t.Context(), "", "clone", "--quiet", "--mirror", input, filepath.Join(parent, "clone.git")); err != nil {
				t.Skipf("the condition doesn't hold for a clone, such as hasconfig before git 2.36: %v", err)
			}
			if refs, _, err := m.Upstream(t.Context(), input); err != nil || !slices.Equal(refs, gittest.Refs(t, git, src)) {
				t.Errorf("Upstream = %q, %v; want the source's refs", refs, err)
			}
		})
	}
}

// Settings for the remote origin, such as remote.origin.proxy, count as for
// Sync, whether or not there's a mirror, and after the input changed. They can
// also be in the mirror's own config.
func TestUpstreamConfigForOrigin(t *testing.T) {
	git, src, m := setup(t)
	set := func(program string) {
		t.Helper()
		gittest.Git(t, git, "", "config", "--global", "remote.origin.uploadpack", program)
	}
	fails := func(when, input string) {
		t.Helper()
		if refs, _, err := m.Upstream(t.Context(), input); err == nil {
			t.Errorf("%s: Upstream = %q, want the setting to make it fail", when, refs)
		}
	}
	other := filepath.Join(t.TempDir(), "other.git")
	gittest.Git(t, git, "", "clone", "--quiet", "--mirror", src, other)
	for _, tt := range []struct{ when, input, oldURL string }{{"no mirror", src, ""}, {"a mirror", src, ""}, {"another input", other, src}} {
		set("no-such-program")
		fails(tt.when, tt.input)
		set("git-upload-pack")
		if _, oldURL, err := m.Upstream(t.Context(), tt.input); err != nil || oldURL != tt.oldURL {
			t.Errorf("%s: old URL %q, %v; want %q", tt.when, oldURL, err, tt.oldURL)
		}
		mustSync(t, m, tt.input)
	}
	gittest.Git(t, git, "", "config", "--global", "--unset", "remote.origin.uploadpack") // git uses the first value
	gittest.Git(t, git, m.Path, "config", "remote.origin.uploadpack", "no-such-program")
	fails("the mirror's config", other)
}

// Failing to read the mirror is an error, as for Sync, and isn't blamed on
// upstream. Its HEAD counts where upstream's isn't on a branch.
func TestUpstreamGitFails(t *testing.T) {
	git, src, m := setup(t)
	gittest.Git(t, git, src, "switch", "--quiet", "--detach", "v1") // on no branch's tip
	mustSync(t, m, src)
	for command, want := range map[string]string{
		"config":       "read the mirror: git ",
		"ls-remote":    "list upstream's refs: git ",
		"symbolic-ref": "read the mirror: git ",
		"rev-parse":    "read the mirror: git ",
	} {
		failing := &Mirror{Path: m.Path, Git: gittest.FakeGit(t, git.Env, `case " $* " in *" `+command+` "*) echo "fatal: simulated" >&2; exit 128 ;; esac
exec "$GIT" "$@"`)}
		refs, _, err := failing.Upstream(t.Context(), src)
		if gitcmd.ExitCode(err) != 128 || !strings.HasPrefix(err.Error(), want) || refs != nil {
			t.Errorf("%s fails: Upstream = %q, %v; want %q and git's error", command, refs, err, want)
		}
	}
}
