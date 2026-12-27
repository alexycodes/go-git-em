package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// writeFile writes a file with the given mode (umask aside) and returns its path.
func writeFile(t *testing.T, dir, name, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// problems returns the problems in err, which must be an *Error.
func problems(t *testing.T, err error) []string {
	t.Helper()
	var cfgErr *Error
	if !errors.As(err, &cfgErr) {
		t.Fatalf("error = %v, want an *Error", err)
	}
	return cfgErr.Problems
}

// abs turns an absolute slash-separated path into one for this system: on
// Windows, "/b/a" isn't absolute, while "C:\b\a" is.
func abs(path string) string {
	if runtime.GOOS == "windows" {
		return `C:` + filepath.FromSlash(path)
	}
	return path
}

// symlink makes a symbolic link, or skips the test where that needs a
// privilege, as on Windows outside Developer Mode.
func symlink(t *testing.T, oldname, newname string) {
	t.Helper()
	if err := os.Symlink(oldname, newname); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("can't make a symbolic link: %v", err)
		}
		t.Fatal(err)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := writeFile(t, dir, "go-git-em.yaml", `
parallel: 2
defaults:
  schedule: "0 0 * * *"
  retention: 30
  timeout: 1h30m
  ssh_key: ~/.ssh/id_ed25519
  test_restore: false
  pull_requests: true
repositories:
  - input: https://example.com/project.git
    output: ./backups/project
    schedule: "0 * * * *"
    retention: 0
    test_restore: true
    pull_requests: false
  - input: git@example.com:other.git
    output: ./backups/other
    timeout: 10m
    ssh_key: ./other_key
    ping: https://ping.example.com/other
`, 0o644)

	f, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := &File{
		Parallel: new(2),
		Defaults: Settings{Schedule: "0 0 * * *", Retention: new(30), Timeout: new(90 * time.Minute), SSHKey: "~/.ssh/id_ed25519", TestRestore: new(false), PullRequests: new(true)},
		Repositories: []Repo{
			{Input: "https://example.com/project.git", Output: "./backups/project", Schedule: "0 * * * *", Retention: new(0), TestRestore: new(true), PullRequests: new(false)},
			{Input: "git@example.com:other.git", Output: "./backups/other", Timeout: new(10 * time.Minute), SSHKey: "./other_key", Ping: "https://ping.example.com/other"},
		},
		Path: path,
	}
	if !reflect.DeepEqual(f, want) {
		t.Errorf("Load =\n%+v\nwant\n%+v", f, want)
	}
}

func TestLoadRelativePath(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "cfg.yaml", "", 0o644)
	t.Chdir(dir)
	f, err := Load("cfg.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "cfg.yaml"); f.Path != want {
		t.Errorf("Path = %q, want %q", f.Path, want)
	}
}

func TestLoadEmptyFile(t *testing.T) {
	path := writeFile(t, t.TempDir(), "cfg.yaml", "# nothing yet\n", 0o644)
	f, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := (&File{Path: path}); !reflect.DeepEqual(f, want) {
		t.Errorf("Load = %+v, want %+v", f, want)
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "nope.yaml"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("error = %v, want fs.ErrNotExist", err)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string // every problem, after the file's path and ": "
	}{
		{
			name: "unknown keys everywhere, all reported",
			content: `defaults:
  retension: 5
  ping: https://ping.example.com/all # for one repository, not every one
repositories:
  - input: a
    output: b
    shedule: "0 0 * * *"
    parallel: 2 # for the whole file, not one repository
verbose: true
`,
			want: []string{
				`line 2: unknown key "retension"`,
				`line 3: unknown key "ping"`,
				`line 7: unknown key "shedule"`,
				`line 8: unknown key "parallel"`,
				`line 9: unknown key "verbose"`,
			},
		},
		{
			name:    "wrong types",
			content: "defaults:\n  retention: many\n  timeout: 30\n  test_restore: maybe\n  pull_requests: 1\nparallel: all\n",
			want: []string{
				"line 2: cannot unmarshal !!str `many` into int",
				"line 3: cannot unmarshal !!int `30` into a duration such as 30m",
				"line 4: cannot unmarshal !!str `maybe` into bool",
				"line 5: cannot unmarshal !!int `1` into bool",
				"line 6: cannot unmarshal !!str `all` into int",
			},
		},
		{
			name:    "not a duration",
			content: "defaults:\n  timeout: soon\n",
			want:    []string{"line 2: cannot unmarshal !!str `soon` into a duration such as 30m"},
		},
		{
			name:    "repositories isn't a list",
			content: "repositories:\n  input: a\n",
			want:    []string{"line 2: cannot unmarshal !!map into a list of repositories"},
		},
		{
			name:    "not a mapping",
			content: "- input: a\n",
			want:    []string{"line 1: cannot unmarshal !!seq into a config file"},
		},
		{
			name:    "duplicate key",
			content: "repositories:\n  - input: a\n    input: b\n",
			want:    []string{`line 3: mapping key "input" already defined at line 2`},
		},
		{
			name:    "syntax error",
			content: "defaults:\n  schedule: @daily\n",
			want:    []string{"line 2: found character that cannot start any token"},
		},
		{
			name:    "two documents",
			content: "repositories: []\n---\nrepositories: []\n",
			want:    []string{"holds more than one YAML document"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeFile(t, t.TempDir(), "cfg.yaml", tt.content, 0o644)
			_, err := Load(path)
			got := problems(t, err)
			var want []string
			for _, w := range tt.want {
				want = append(want, path+": "+w)
			}
			if !slices.Equal(got, want) {
				t.Errorf("problems =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

func TestResolveSettings(t *testing.T) {
	f := &File{
		Path: abs("/etc/go-git-em/cfg.yaml"),
		Defaults: Settings{
			Schedule:     "0 0 * * *",
			Retention:    new(10),
			Timeout:      new(time.Hour),
			TestRestore:  new(false),
			PullRequests: new(true),
		},
		Repositories: []Repo{
			{Input: "https://example.com/a.git", Output: abs("/b/a")},
			{
				Input:        "https://example.com/b.git",
				Output:       abs("/b/b"),
				Schedule:     "0 * * * *",
				Retention:    new(0), // 0 is set: keep everything, not the default
				Timeout:      new(time.Minute),
				TestRestore:  new(true),
				PullRequests: new(false),
			},
		},
	}
	got, err := Resolve(f, Options{WorkDir: abs("/work")})
	if err != nil {
		t.Fatal(err)
	}
	want := []Repository{
		{Input: "https://example.com/a.git", Output: abs("/b/a"), Schedule: "0 0 * * *", Retention: 10, Timeout: time.Hour, TestRestore: false, PullRequests: true},
		{Input: "https://example.com/b.git", Output: abs("/b/b"), Schedule: "0 * * * *", Retention: 0, Timeout: time.Minute, TestRestore: true, PullRequests: false},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Resolve =\n%+v\nwant\n%+v", got, want)
	}
}

func TestResolveBuiltInDefaults(t *testing.T) {
	f := &File{
		Path: abs("/etc/go-git-em/cfg.yaml"),
		Repositories: []Repo{
			{Input: "https://example.com/a.git", Output: abs("/b/a")},
			{Input: "https://example.com/b.git", Output: abs("/b/b"), TestRestore: new(false), PullRequests: new(true)},
		},
	}
	got, err := Resolve(f, Options{WorkDir: abs("/work")})
	if err != nil {
		t.Fatal(err)
	}
	// No schedule, retention 0 (without a retention, every snapshot is kept),
	// test restores unless turned off, and no review refs unless turned on.
	want := []Repository{
		{Input: "https://example.com/a.git", Output: abs("/b/a"), Retention: 0, Timeout: DefaultTimeout, TestRestore: true},
		{Input: "https://example.com/b.git", Output: abs("/b/b"), Retention: 0, Timeout: DefaultTimeout, TestRestore: false, PullRequests: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Resolve =\n%+v\nwant\n%+v", got, want)
	}
	if DefaultTimeout != 30*time.Minute {
		t.Errorf("DefaultTimeout = %v, want 30m", DefaultTimeout)
	}
}

func TestResolvePaths(t *testing.T) {
	f := &File{
		Path: abs("/etc/go-git-em/cfg.yaml"),
		Repositories: []Repo{
			// Local inputs and outputs resolve against the file's directory...
			{Input: "./src", Output: "out"},
			{Input: "src2", Output: "../backups/x/"},
			{Input: abs("/srv/git/abs.git"), Output: abs("/backups/abs")},
			// ...after ~/ expands to the home directory.
			{Input: "~/repos/mine", Output: "~/backups/mine"},
			{Input: "~", Output: "~/backups/home"},
			// URLs stay as written.
			{Input: "https://example.com/a.git", Output: "o1"},
			{Input: "ssh://git@example.com:2222/a.git", Output: "o2"},
			{Input: "git@example.com:a.git", Output: "o3"},
			{Input: "file:///srv/git/a.git", Output: "o4"},
			{Input: "example.com:a.git", Output: "o5"},
		},
	}
	got, err := Resolve(f, Options{
		Input:   &Repo{Input: "flag-src", Output: "flag-out"}, // against WorkDir
		WorkDir: abs("/work"),
		Home:    abs("/home/me"),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]string{
		{abs("/etc/go-git-em/src"), abs("/etc/go-git-em/out")},
		{abs("/etc/go-git-em/src2"), abs("/etc/backups/x")},
		{abs("/srv/git/abs.git"), abs("/backups/abs")},
		{abs("/home/me/repos/mine"), abs("/home/me/backups/mine")},
		{abs("/home/me"), abs("/home/me/backups/home")},
		{"https://example.com/a.git", abs("/etc/go-git-em/o1")},
		{"ssh://git@example.com:2222/a.git", abs("/etc/go-git-em/o2")},
		{"git@example.com:a.git", abs("/etc/go-git-em/o3")},
		{"file:///srv/git/a.git", abs("/etc/go-git-em/o4")},
		{"example.com:a.git", abs("/etc/go-git-em/o5")},
		{abs("/work/flag-src"), abs("/work/flag-out")},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d repositories, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].Input != w[0] || got[i].Output != w[1] {
			t.Errorf("repository %d: input, output = %q, %q; want %q, %q", i+1, got[i].Input, got[i].Output, w[0], w[1])
		}
	}
}

// On Windows, a path from the root is on the config file's drive, and one
// relative to a drive's current directory is a problem.
func TestResolveWindowsPaths(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows paths")
	}
	f := &File{
		Path: `D:\conf\cfg.yaml`,
		Repositories: []Repo{
			{Input: `C:\repos\a`, Output: `/backups/a`},
			{Input: `\\server\share\b`, Output: `\backups\b`},
			{Input: "https://example.com/c.git", Output: `E:\backups\c`},
			{Input: "https://example.com/d.git", Output: `~\backups\d`},
		},
	}
	got, err := Resolve(f, Options{WorkDir: `C:\work`, Home: `C:\Users\me`})
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]string{
		{`C:\repos\a`, `D:\backups\a`},
		{`\\server\share\b`, `D:\backups\b`},
		{"https://example.com/c.git", `E:\backups\c`},
		{"https://example.com/d.git", `C:\Users\me\backups\d`},
	}
	for i, w := range want {
		if got[i].Input != w[0] || got[i].Output != w[1] {
			t.Errorf("repository %d: input, output = %q, %q; want %q, %q", i+1, got[i].Input, got[i].Output, w[0], w[1])
		}
	}

	f.Repositories = []Repo{{Input: `E:repos\e`, Output: "e"}}
	_, err = Resolve(f, Options{WorkDir: `C:\work`})
	wantProblems := []string{`repository 1 (E:repos\e): input "E:repos\\e": write E:\repos\e: without a \ after the drive, the path depends on that drive's current directory`}
	if got := problems(t, err); !slices.Equal(got, wantProblems) {
		t.Errorf("problems = %q, want %q", got, wantProblems)
	}
}

func TestResolveRelativeFilePath(t *testing.T) {
	// A File built by hand may have a relative Path: it resolves against WorkDir.
	f := &File{Path: "conf/cfg.yaml", Repositories: []Repo{{Input: "src", Output: "out"}}}
	got, err := Resolve(f, Options{WorkDir: abs("/work")})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Input != abs("/work/conf/src") || got[0].Output != abs("/work/conf/out") {
		t.Errorf("input, output = %q, %q", got[0].Input, got[0].Output)
	}
}

func TestResolveInputRepo(t *testing.T) {
	f := &File{
		Path:         abs("/etc/go-git-em/cfg.yaml"),
		Defaults:     Settings{Schedule: "0 0 * * *", Retention: new(10)},
		Repositories: []Repo{{Input: "https://example.com/a.git", Output: abs("/b/a")}},
	}
	tests := []struct {
		name  string
		input Repo
		want  Repository
	}{
		{
			name:  "defaults apply",
			input: Repo{Input: "https://example.com/b.git", Output: "b"},
			want:  Repository{Input: "https://example.com/b.git", Output: abs("/work/b"), Schedule: "0 0 * * *", Retention: 10, Timeout: DefaultTimeout, TestRestore: true},
		},
		{
			name:  "--schedule and --retention",
			input: Repo{Input: "https://example.com/b.git", Output: "b", Settings: Settings{Schedule: "0 * * * *", Retention: new(0)}},
			want:  Repository{Input: "https://example.com/b.git", Output: abs("/work/b"), Schedule: "0 * * * *", Retention: 0, Timeout: DefaultTimeout, TestRestore: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Resolve(f, Options{Input: &tt.input, WorkDir: abs("/work")})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 2 || !reflect.DeepEqual(got[1], tt.want) {
				t.Errorf("Resolve = %+v, want the file's repository then %+v", got, tt.want)
			}
		})
	}
}

func TestResolveFlagsOnly(t *testing.T) {
	got, err := Resolve(nil, Options{Input: &Repo{Input: "src", Output: "out"}, WorkDir: abs("/work")})
	if err != nil {
		t.Fatal(err)
	}
	want := []Repository{{Input: abs("/work/src"), Output: abs("/work/out"), Retention: 0, Timeout: DefaultTimeout, TestRestore: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Resolve = %+v, want %+v", got, want)
	}
}

func TestResolveSSHKey(t *testing.T) {
	fileDir, workDir := t.TempDir(), t.TempDir()
	fileKey := writeFile(t, fileDir, "file_key", "key", 0o600)
	repoKey := writeFile(t, fileDir, "repo_key", "key", 0o600)
	flagKey := writeFile(t, workDir, "flag_key", "key", 0o400)
	f := &File{
		Path:     filepath.Join(fileDir, "cfg.yaml"),
		Defaults: Settings{SSHKey: "file_key"},
		Repositories: []Repo{
			{Input: "git@example.com:a.git", Output: "a"},
			{Input: "git@example.com:b.git", Output: "b", SSHKey: "repo_key"},
		},
	}

	got, err := Resolve(f, Options{WorkDir: workDir})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].SSHKey != fileKey || got[1].SSHKey != repoKey {
		t.Errorf("without --ssh-key: keys = %q, %q; want %q, %q", got[0].SSHKey, got[1].SSHKey, fileKey, repoKey)
	}

	// --ssh-key replaces defaults.ssh_key, resolved against the current
	// directory. A repository's own key still wins.
	got, err = Resolve(f, Options{SSHKey: "flag_key", WorkDir: workDir})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].SSHKey != flagKey || got[1].SSHKey != repoKey {
		t.Errorf("with --ssh-key: keys = %q, %q; want %q, %q", got[0].SSHKey, got[1].SSHKey, flagKey, repoKey)
	}
}

func TestResolveSSHKeyProblems(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "open_key", "key", 0o644)
	writeFile(t, dir, "group_key", "key", 0o640)
	writeFile(t, dir, "good_key", "key", 0o600)
	if err := os.Mkdir(filepath.Join(dir, "key_dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	f := &File{
		Path:     filepath.Join(dir, "cfg.yaml"),
		Defaults: Settings{SSHKey: "missing_key"},
		Repositories: []Repo{
			{Input: "git@example.com:a.git", Output: "a"},
			{Input: "git@example.com:b.git", Output: "b"}, // the same default key: reported once
			{Input: "git@example.com:c.git", Output: "c", SSHKey: "open_key"},
			{Input: "git@example.com:d.git", Output: "d", SSHKey: "group_key"},
			{Input: "git@example.com:e.git", Output: "e", SSHKey: "key_dir"},
			{Input: "git@example.com:f.git", Output: "f", SSHKey: "good_key"},
		},
	}
	_, err := Resolve(f, Options{WorkDir: dir})
	want := []string{
		"repository 5 (git@example.com:e.git): ssh_key " + filepath.Join(dir, "key_dir") + " isn't a regular file",
		"defaults: ssh_key " + filepath.Join(dir, "missing_key") + " doesn't exist",
	}
	if runtime.GOOS != "windows" { // where keys have no Unix permissions to check
		open, group := filepath.Join(dir, "open_key"), filepath.Join(dir, "group_key")
		want = append([]string{
			"repository 3 (git@example.com:c.git): ssh_key " + open + " has permissions 0644, and OpenSSH refuses a private key that other users can access: run chmod 600 " + open,
			"repository 4 (git@example.com:d.git): ssh_key " + group + " has permissions 0640, and OpenSSH refuses a private key that other users can access: run chmod 600 " + group,
		}, want...)
	}
	if got := problems(t, err); !slices.Equal(got, want) {
		t.Errorf("problems =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// A command that connects nowhere uses no key, so none is checked.
	if _, err := Resolve(f, Options{WorkDir: dir, Offline: true}); err != nil {
		t.Errorf("offline: %v", err)
	}
}

func TestResolveSSHKeyInsideAFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a path inside a file as one that doesn't exist")
	}
	dir := t.TempDir()
	writeFile(t, dir, "key", "key", 0o600)
	f := &File{Path: filepath.Join(dir, "cfg.yaml"), Repositories: []Repo{{Input: "git@example.com:a.git", Output: "a", SSHKey: "key/inside"}}}
	_, err := Resolve(f, Options{WorkDir: dir})
	want := []string{"repository 1 (git@example.com:a.git): ssh_key: stat " + filepath.Join(dir, "key", "inside") + ": not a directory"}
	if got := problems(t, err); !slices.Equal(got, want) {
		t.Errorf("problems = %q, want %q", got, want)
	}
	if err.Error() != want[0] { // a single problem isn't counted
		t.Errorf("Error() = %q, want %q", err, want[0])
	}
}

func TestResolveUnusedDefaultKey(t *testing.T) {
	// Every repository has its own key, so a missing default key doesn't matter.
	dir := t.TempDir()
	writeFile(t, dir, "own_key", "key", 0o600)
	f := &File{
		Path:         filepath.Join(dir, "cfg.yaml"),
		Defaults:     Settings{SSHKey: "missing_key"},
		Repositories: []Repo{{Input: "git@example.com:a.git", Output: "a", SSHKey: "own_key"}},
	}
	if _, err := Resolve(f, Options{WorkDir: dir}); err != nil {
		t.Errorf("Resolve: %v", err)
	}
	// Nor does one under ~/ without a HOME.
	f.Defaults.SSHKey = "~/.ssh/id_ed25519"
	if _, err := Resolve(f, Options{WorkDir: dir}); err != nil {
		t.Errorf("Resolve with ~/ and no HOME: %v", err)
	}
	// --ssh-key replaces the missing default key, which then isn't checked either.
	writeFile(t, dir, "flag_key", "key", 0o600)
	f.Defaults.SSHKey = "missing_key"
	f.Repositories[0].SSHKey = ""
	if _, err := Resolve(f, Options{SSHKey: "flag_key", WorkDir: dir}); err != nil {
		t.Errorf("Resolve with --ssh-key: %v", err)
	}
}

func TestResolveDefaultKeyNoHome(t *testing.T) {
	// A default key that two repositories use and that can't be resolved: one problem.
	f := &File{
		Path:     abs("/etc/go-git-em/cfg.yaml"),
		Defaults: Settings{SSHKey: "~/.ssh/id_ed25519"},
		Repositories: []Repo{
			{Input: "git@example.com:a.git", Output: "a"},
			{Input: "git@example.com:b.git", Output: "b"},
		},
	}
	_, err := Resolve(f, Options{WorkDir: abs("/work")})
	want := []string{`defaults: ssh_key "~/.ssh/id_ed25519": can't expand ~ because ` + noHome()}
	if got := problems(t, err); !slices.Equal(got, want) {
		t.Errorf("problems = %q, want %q", got, want)
	}
}

func TestResolveProblems(t *testing.T) {
	f := &File{
		Path:     abs("/etc/go-git-em/cfg.yaml"),
		Parallel: new(0),
		Defaults: Settings{
			Schedule:  "0 * * *",
			Retention: new(-1),
			Timeout:   new(time.Duration(0)),
		},
		Repositories: []Repo{
			{Output: "a"},
			{Input: "./src"},
			{Input: "-oProxyCommand=evil", Output: "c"},
			{Input: "--upload-pack=evil", Output: "d"},
			{
				Input:     "https://example.com/e.git",
				Output:    "./a/",
				Schedule:  "@fortnightly",
				Retention: new(-5),
				Timeout:   new(-time.Minute),
			},
			{Input: "https://example.com/f.git", Output: abs("/etc/go-git-em/a")},
		},
	}
	_, err := Resolve(f, Options{
		Input:   &Repo{Input: "https://example.com/g.git", Output: abs("/etc/go-git-em/c"), Schedule: "0 3 ? * *"},
		WorkDir: abs("/work"),
	})
	want := []string{
		"parallel must be at least 1, got 0",
		`defaults: schedule "0 * * *": expected exactly 5 fields, found 4: [0 * * *]`,
		"defaults: retention must be 0 or more, got -1",
		"defaults: timeout must be more than 0, got 0s",
		"repository 1: input is required",
		"repository 2 (./src): output is required",
		`repository 3 (-oProxyCommand=evil): input starts with "-", which git would read as an option`,
		`repository 4 (--upload-pack=evil): input starts with "-", which git would read as an option`,
		"repository 5 (https://example.com/e.git): output " + abs("/etc/go-git-em/a") + " is already used by repository 1",
		`repository 5 (https://example.com/e.git): schedule "@fortnightly": only the 5 cron fields are supported, such as "0 3 * * *"`,
		"repository 5 (https://example.com/e.git): retention must be 0 or more, got -5",
		"repository 5 (https://example.com/e.git): timeout must be more than 0, got -1m0s",
		"repository 6 (https://example.com/f.git): output " + abs("/etc/go-git-em/a") + " is already used by repository 1",
		"--input repository (https://example.com/g.git): output " + abs("/etc/go-git-em/c") + " is already used by repository 3 (-oProxyCommand=evil)",
		`--input repository (https://example.com/g.git): schedule "0 3 ? * *": "?" isn't supported: use "*"`,
	}
	if got := problems(t, err); !slices.Equal(got, want) {
		t.Errorf("problems =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if msg := err.Error(); !strings.HasPrefix(msg, "15 problems: parallel must be") {
		t.Errorf("Error() = %q", msg)
	}
}

func TestResolveParallel(t *testing.T) {
	for parallel, want := range map[int][]string{
		-1: {"parallel must be at least 1, got -1"},
		0:  {"parallel must be at least 1, got 0"},
		1:  nil,
	} {
		f := &File{Path: abs("/etc/go-git-em/cfg.yaml"), Parallel: &parallel, Repositories: []Repo{{Input: "src", Output: "out"}}}
		_, err := Resolve(f, Options{WorkDir: abs("/work")})
		var got []string
		if err != nil {
			got = problems(t, err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("parallel %d: problems = %q, want %q", parallel, got, want)
		}
	}
}

func TestResolvePing(t *testing.T) {
	resolve := func(ping string) ([]Repository, error) {
		return Resolve(&File{
			Path:         abs("/etc/go-git-em/cfg.yaml"),
			Repositories: []Repo{{Input: "https://example.com/a.git", Output: "a", Ping: ping}, {Input: "https://example.com/b.git", Output: "b"}},
		}, Options{WorkDir: abs("/work")})
	}
	for _, ping := range []string{
		"", // not set
		"https://ping.example.com/token",
		"HTTP://user:secret@127.0.0.1:8080/push/token?status=up&msg=OK",
		"http://[::1]",
	} {
		got, err := resolve(ping)
		if err != nil {
			t.Errorf("ping %q: %v", ping, err)
			continue
		}
		// As written, and only on the repository that sets it.
		if got[0].Ping != ping || got[1].Ping != "" {
			t.Errorf("ping %q: got %q, and %q for the other repository", ping, got[0].Ping, got[1].Ping)
		}
	}
	for _, ping := range []string{
		"token",
		"ping.example.com/token",
		"/ping/token",
		"//ping.example.com/token",
		"ftp://ping.example.com/token",
		"mailto:token@example.com",
		"https:token",
		"https:///token",
		"https://:443/token",
		"https://ping.example.com/token ",
		"https://ping.example.com/token?msg=all good",
		"https://ping.example.com/token\n",    // such as from a file
		"https://ping.example.com/token%zz",   // url.Parse's errors for the last two
		"https://user:token/ping.example.com", // quote the part that's wrong
	} {
		_, err := resolve(ping)
		want := []string{"repository 1 (https://example.com/a.git): ping isn't a valid http:// or https:// URL (not shown here, as it can hold a secret)"}
		if err == nil {
			t.Errorf("ping %q: no error", ping)
		} else if got := problems(t, err); !slices.Equal(got, want) {
			t.Errorf("ping %q: problems = %q, want %q", ping, got, want)
		}
	}
}

func TestResolveCronNeedsSchedule(t *testing.T) {
	f := &File{
		Path: abs("/etc/go-git-em/cfg.yaml"),
		Repositories: []Repo{
			{Input: "https://example.com/a.git", Output: "a"},
			{Input: "https://example.com/b.git", Output: "b", Schedule: "0 0 * * *"},
		},
	}
	// The other commands run without schedules.
	if _, err := Resolve(f, Options{WorkDir: abs("/work")}); err != nil {
		t.Fatalf("without Cron: %v", err)
	}

	_, err := Resolve(f, Options{Cron: true, WorkDir: abs("/work")})
	want := []string{"repository 1 (https://example.com/a.git): no schedule: the cron command needs one, on the repository or in defaults (the backup command runs without)"}
	if got := problems(t, err); !slices.Equal(got, want) {
		t.Errorf("problems = %q, want %q", got, want)
	}

	// A schedule in defaults covers every repository.
	f.Defaults.Schedule = "0 * * * *"
	got, err := Resolve(f, Options{Cron: true, WorkDir: abs("/work")})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Schedule != "0 * * * *" || got[1].Schedule != "0 0 * * *" {
		t.Errorf("schedules = %q, %q", got[0].Schedule, got[1].Schedule)
	}
}

func TestResolveNoRepositories(t *testing.T) {
	for _, f := range []*File{nil, {Path: abs("/etc/go-git-em/cfg.yaml")}} {
		_, err := Resolve(f, Options{WorkDir: abs("/work")})
		want := []string{"no repositories to back up: list them in a config file, go-git-em.yaml in the current directory or one given with --config, or give one with --input and --output"}
		if got := problems(t, err); !slices.Equal(got, want) {
			t.Errorf("Resolve(%v): problems = %q, want %q", f, got, want)
		}
	}
}

func TestResolveNoHome(t *testing.T) {
	f := &File{Path: abs("/etc/go-git-em/cfg.yaml"), Repositories: []Repo{{Input: "~/src", Output: "~/out"}}}
	_, err := Resolve(f, Options{WorkDir: abs("/work")})
	want := []string{
		`repository 1 (~/src): input "~/src": can't expand ~ because ` + noHome(),
		`repository 1 (~/src): output "~/out": can't expand ~ because ` + noHome(),
	}
	if got := problems(t, err); !slices.Equal(got, want) {
		t.Errorf("problems =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestIsLocal(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{"src", true},
		{"./src", true},
		{"/srv/git/a.git", true},
		{"~/repos/a", true},
		{"./dir:with:colons", true}, // a slash before the first colon
		{"a/b:c", true},
		{"https://example.com/a.git", false},
		{"ssh://git@example.com/a.git", false},
		{"git+ssh://example.com/a.git", false},
		{"file:///srv/git/a.git", false},
		{"git@example.com:a.git", false},
		{"example.com:a.git", false},
		{"host:", false},
		{"1http://x", false}, // not a URL (bad scheme), but scp-like: host "1http"
	}
	for _, tt := range tests {
		if got := isLocal(tt.input); got != tt.want {
			t.Errorf("isLocal(%q) = %v, want %v", tt.input, got, tt.want)
		}
	}
}

// A drive letter makes a local path where paths can start with one, and an
// scp-like "host:path" elsewhere.
func TestIsLocalDrive(t *testing.T) {
	t.Cleanup(func(was bool) func() { return func() { drives = was } }(drives))
	for _, d := range []bool{false, true} {
		drives = d
		for _, input := range []string{`C:\repos\a`, "c:/repos/a", "C:"} {
			if got := isLocal(input); got != d {
				t.Errorf("drives = %v: isLocal(%q) = %v, want %v", d, input, got, d)
			}
		}
		if isLocal("CC:repos") {
			t.Errorf("drives = %v: isLocal(%q) = true, want false", d, "CC:repos")
		}
	}
}

func TestIsURL(t *testing.T) {
	tests := []struct {
		s    string
		want bool
	}{
		{"https://example.com/a.git", true},
		{"git+ssh://x/y", true},
		{"a.b-c+d://x", true},
		{"file:///x", true},
		{"1http://x", false},
		{"://x", false},
		{"ht tp://x", false},
		{"https:/x", false},
		{"git@example.com:a.git", false},
		{"./x://y", false},
	}
	for _, tt := range tests {
		if got := isURL(tt.s); got != tt.want {
			t.Errorf("isURL(%q) = %v, want %v", tt.s, got, tt.want)
		}
	}
}

func TestResolveSameDirectory(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, real, filepath.Join(dir, "link"))
	f := &File{
		Path: filepath.Join(dir, "cfg.yaml"),
		Repositories: []Repo{
			{Input: "https://example.com/a.git", Output: "real/out"},
			// The same directory through a symlink, even though "out" doesn't exist yet.
			{Input: "https://example.com/b.git", Output: "link/out"},
			{Input: "https://example.com/c.git", Output: "real/other"},
		},
	}
	_, err := Resolve(f, Options{WorkDir: dir})
	want := []string{"repository 2 (https://example.com/b.git): output " + filepath.Join(dir, "link", "out") + " is the same directory as " +
		filepath.Join(dir, "real", "out") + ", already used by repository 1 (https://example.com/a.git)"}
	if got := problems(t, err); !slices.Equal(got, want) {
		t.Errorf("problems =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestResolveSameDirectoryCase(t *testing.T) {
	f := &File{
		Path: abs("/etc/go-git-em/cfg.yaml"),
		Repositories: []Repo{
			{Input: "https://example.com/a.git", Output: abs("/backups/Project")},
			{Input: "https://example.com/b.git", Output: abs("/backups/project")},
		},
	}
	// Where file names keep case, as on Linux by default, these are two directories...
	t.Cleanup(func(was bool) func() { return func() { caseInsensitive = was } }(caseInsensitive))
	caseInsensitive = false
	if _, err := Resolve(f, Options{WorkDir: abs("/work")}); err != nil {
		t.Errorf("case-sensitive: %v", err)
	}
	// ...and where they don't, as on macOS and Windows by default, one.
	caseInsensitive = true
	_, err := Resolve(f, Options{WorkDir: abs("/work")})
	want := []string{"repository 2 (https://example.com/b.git): output " + abs("/backups/project") + " is the same directory as " + abs("/backups/Project") + ", already used by repository 1 (https://example.com/a.git)"}
	if got := problems(t, err); !slices.Equal(got, want) {
		t.Errorf("case-insensitive: problems = %q, want %q", got, want)
	}
}

func TestDirKey(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir) // the temporary directory may itself be behind a symlink (macOS)
	if err != nil {
		t.Fatal(err)
	}
	symlink(t, filepath.Join(real, "target"), filepath.Join(dir, "dangling"))
	t.Cleanup(func(was bool) func() { return func() { caseInsensitive = was } }(caseInsensitive))
	caseInsensitive = false
	tests := []struct{ path, want string }{
		{dir, real},
		{filepath.Join(dir, "new", "deeper"), filepath.Join(real, "new", "deeper")},
		// A symlink to a directory that doesn't exist yet can't be resolved: it stays.
		{filepath.Join(dir, "dangling", "x"), filepath.Join(real, "dangling", "x")},
		{abs("/no/such/dir"), abs("/no/such/dir")},
	}
	for _, tt := range tests {
		if got := dirKey(tt.path); got != tt.want {
			t.Errorf("dirKey(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

func TestResolveKeyOwnedByAnotherUser(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root, to give the key to another user")
	}
	// OpenSSH uses a key that another user owns, whatever its mode, such as
	// a key mounted read-only from a Kubernetes secret. So does go-git-em.
	dir := t.TempDir()
	key := writeFile(t, dir, "key", "key", 0o644)
	if err := os.Chown(key, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	f := &File{Path: filepath.Join(dir, "cfg.yaml"), Defaults: Settings{SSHKey: "key"},
		Repositories: []Repo{{Input: "git@example.com:a.git", Output: "a"}}}
	if _, err := Resolve(f, Options{WorkDir: dir}); err != nil {
		t.Errorf("Resolve: %v", err)
	}
}

func TestResolveUnreadableKey(t *testing.T) {
	switch {
	case os.Getuid() == 0:
		t.Skip("root can read any file")
	case runtime.GOOS == "windows":
		t.Skip("chmod can't take read access away on Windows")
	}
	dir := t.TempDir()
	writeFile(t, dir, "key", "key", 0o000)
	f := &File{Path: filepath.Join(dir, "cfg.yaml"), Defaults: Settings{SSHKey: "key"},
		Repositories: []Repo{{Input: "git@example.com:a.git", Output: "a"}}}
	_, err := Resolve(f, Options{WorkDir: dir})
	want := []string{"defaults: ssh_key " + filepath.Join(dir, "key") + " can't be read: permission denied"}
	if got := problems(t, err); !slices.Equal(got, want) {
		t.Errorf("problems = %q, want %q", got, want)
	}
}

func TestRedact(t *testing.T) {
	tests := []struct{ input, want string }{
		{"https://user:secret@example.com/a.git", "https://xxxxx@example.com/a.git"},
		{"https://ghp_token@github.com/a.git", "https://xxxxx@github.com/a.git"},
		{"HTTP://user:secret@example.com/a.git", "HTTP://xxxxx@example.com/a.git"},
		{"https://user:p@ss@example.com/a.git", "https://xxxxx@example.com/a.git"},
		{"ftps://user:secret@example.com/a.git", "ftps://xxxxx@example.com/a.git"},
		{"ssh://git:secret@example.com/a.git", "ssh://git:xxxxx@example.com/a.git"},
		{"git+ssh://me:secret@example.com/a.git", "git+ssh://me:xxxxx@example.com/a.git"},
		// A "/" in the password, where git would end the host.
		{"https://me:sec/ret@example.com/a.git", "https://xxxxx@example.com/a.git"},
		{"https://me:s/ecr@et@example.com", "https://xxxxx@example.com"},
		{"https://me:s@c:r/et@example.com", "https://xxxxx@example.com"},
		{"https://me:/secret@example.com:8443/a.git", "https://xxxxx@example.com:8443/a.git"},
		{"ssh://git:sec/ret@example.com/a.git", "ssh://git:xxxxx@example.com/a.git"},
		{"https://me:secret@[::1]:8443/a.git", "https://xxxxx@[::1]:8443/a.git"},
		// Nothing to hide.
		{"https://[::1]:8443/users/@me/a.git", "https://[::1]:8443/users/@me/a.git"},
		{"https://example.com:8443/users/@me/a.git", "https://example.com:8443/users/@me/a.git"},
		{"https://example.com:/a.git", "https://example.com:/a.git"},
		{"ssh://git@::1/a.git", "ssh://git@::1/a.git"},
		{"ssh://git@example.com:me/a.git", "ssh://git@example.com:me/a.git"},
		{"ssh://git@example.com:2222/a.git", "ssh://git@example.com:2222/a.git"},
		{"https://example.com/a.git", "https://example.com/a.git"},
		{"https://example.com/users/@me/a.git", "https://example.com/users/@me/a.git"},
		{"file:///srv/git/a.git", "file:///srv/git/a.git"},
		{"git@example.com:a.git", "git@example.com:a.git"},
		{"/srv/git/me@home", "/srv/git/me@home"},
	}
	for _, tt := range tests {
		if got := Redact(tt.input); got != tt.want {
			t.Errorf("Redact(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestRedactPing(t *testing.T) {
	tests := []struct{ ping, want string }{
		{"", ""},
		{"https://ping.example.com/token", "https://ping.example.com/xxxxx"},
		{"http://127.0.0.1:8080/push/token?status=up", "http://127.0.0.1:8080/xxxxx"},
		{"https://ping.example.com?key=token", "https://ping.example.com/xxxxx"},
		{"https://ping.example.com#token", "https://ping.example.com/xxxxx"},
		{"https://me:secret@ping.example.com/token", "https://xxxxx@ping.example.com/xxxxx"},
		{"https://me:s@cret@ping.example.com", "https://xxxxx@ping.example.com"},
		// An "@" after the host isn't about a user.
		{"https://ping.example.com/token@home", "https://ping.example.com/xxxxx"},
		{"https://ping.example.com?user=token@home", "https://ping.example.com/xxxxx"},
		// Nothing to hide.
		{"https://ping.example.com", "https://ping.example.com"},
		{"https://ping.example.com/", "https://ping.example.com/"},
	}
	for _, tt := range tests {
		if got := RedactPing(tt.ping); got != tt.want {
			t.Errorf("RedactPing(%q) = %q, want %q", tt.ping, got, tt.want)
		}
	}
}

func TestResolveProblemsHideCredentials(t *testing.T) {
	f := &File{Path: abs("/etc/go-git-em/cfg.yaml"), Repositories: []Repo{{Input: "https://me:hunter2@example.com/a.git"}}}
	_, err := Resolve(f, Options{WorkDir: abs("/work")})
	want := []string{"repository 1 (https://xxxxx@example.com/a.git): output is required"}
	if got := problems(t, err); !slices.Equal(got, want) {
		t.Errorf("problems = %q, want %q", got, want)
	}
}

// git takes the start of a password with a "/" in it for a port.
func TestResolveSlashInPassword(t *testing.T) {
	const problem = `input has a port that isn't a number: a "/" in a password must be written %2F`
	for input, want := range map[string]string{
		"https://me:hun/ter2@example.com/a.git":      "repository 1 (https://xxxxx@example.com/a.git): " + problem,
		"https://me:a]b/hunter2@example.com/a.git":   "repository 1 (https://xxxxx@example.com/a.git): " + problem,
		"ssh://git:hun/ter2@example.com/a.git":       "repository 1 (ssh://git:xxxxx@example.com/a.git): " + problem,
		"https://example.com:org/a.git":              "repository 1 (https://example.com:org/a.git): " + problem,
		"https://me:hun%2Fter2@example.com/a.git":    "",
		"https://me:hunter2@example.com:8443/a.git":  "",
		"https://[2001:db8::1]/a.git":                "",
		"https://me:hunter2@[2001:db8::1]:443/a.git": "",
		"https://example.com:/@me/a.git":             "",
		"ssh://git@::1/srv/@me/a.git":                "",
		"ssh://::1/srv/@me/a.git":                    "",
		"ssh://git@example.com:22/a.git":             "",
		"ssh://git@example.com:org/a.git":            "", // git and ssh fail on it, without a password to show
	} {
		_, err := Resolve(&File{Path: abs("/etc/go-git-em/cfg.yaml"), Repositories: []Repo{{Input: input, Output: "out"}}}, Options{WorkDir: abs("/work")})
		if want == "" {
			if err != nil {
				t.Errorf("%s: %v", input, err)
			}
			continue
		}
		if got := problems(t, err); !slices.Equal(got, []string{want}) {
			t.Errorf("%s: problems = %q, want %q", input, got, want)
		}
	}
}

func TestSplitSecret(t *testing.T) {
	tests := map[string]string{
		"https://user:secret@example.com/a.git": "user:secret",
		"https://ghp_token@github.com/a.git":    "ghp_token",
		"https://user:p@ss@example.com/a.git":   "user:p@ss",
		"https://user:pa/ss@example.com/a.git":  "user:pa/ss",
		"ssh://git:secret@example.com/a.git":    "secret",
		"ssh://git:sec/ret@example.com/a.git":   "sec/ret",
		"ssh://git@example.com:2222/a.git":      "",
		"https://example.com/users/@me/a.git":   "",
		"git@example.com:a.git":                 "",
		"/srv/git/me@home":                      "",
	}
	for input, want := range tests {
		before, secret, after := splitSecret(input)
		if secret != want || before+secret+after != input {
			t.Errorf("splitSecret(%q) = %q, %q, %q; want the secret %q", input, before, secret, after, want)
		}
	}
}

func TestCredentialReplacements(t *testing.T) {
	tests := []struct {
		input      string
		text, want string
	}{
		{"https://example.com/a.git", "", ""}, // nothing to hide: no pairs
		{"https://me:hunter2@example.com/a.git", "clone https://me:hunter2@example.com/a.git: me:hunter2@example.com", "clone https://xxxxx@example.com/a.git: xxxxx@example.com"},
		// Without "@<host>" after it, a password could be a word anywhere.
		{"https://me:backup@example.com/a.git", "a backup of me:backup@example.com", "a backup of xxxxx@example.com"},
		// With it, the password is hidden even when the text lost what came before.
		{"https://me:hunter2@example.com/a.git", "...unter2@example.com, ...hunter2@example.com", "...unter2@example.com, ...xxxxx@example.com"},
		{"https://me:abc:defgh@example.com/a.git", "...c:defgh@example.com, me:abc:defgh@example.com", "...c:defgh@example.com, xxxxx@example.com"},
		{"https://ghp_0123456789abcdefghij:x-oauth-basic@github.com/a.git", "...ghp_0123456789abcdefghij:x-oauth-basic@github.com", "...xxxxx@github.com"},
		{"https://shorttok@git.example.com/a.git", "fatal: shorttok@git.example.com/a.git", "fatal: xxxxx@git.example.com/a.git"},
		// An empty password alone would hide every "@<host>".
		{"https://me:@example.com/a.git", "me:@example.com, ssh://git@example.com/b.git", "xxxxx@example.com, ssh://git@example.com/b.git"},
		// A user name isn't rewritten anywhere else.
		{"https://backup-robot-account-01@github.com/a.git", "/backups/backup-robot-account-01, github.com/backup-robot-account-01", "/backups/backup-robot-account-01, github.com/backup-robot-account-01"},
		{"https://me:hun/ter2@example.com/a.git", "fatal: unable to access 'https://me:hun/ter2@example.com/a.git/': hun/ter2@example.com", "fatal: unable to access 'https://xxxxx@example.com/a.git/': xxxxx@example.com"},
		// For ssh only the password is secret.
		{"ssh://deploy:pw@example.com/a.git", "deploy:pw@example.com, rpw@example.org", "deploy:xxxxx@example.com, rpw@example.org"},
	}
	for _, tt := range tests {
		pairs := CredentialReplacements(tt.input)
		if tt.text == "" {
			if pairs != nil {
				t.Errorf("CredentialReplacements(%q) = %q, want nil", tt.input, pairs)
			}
			continue
		}
		if got := strings.NewReplacer(pairs...).Replace(tt.text); got != tt.want {
			t.Errorf("%s: %q became %q, want %q", tt.input, tt.text, got, tt.want)
		}
	}
}
