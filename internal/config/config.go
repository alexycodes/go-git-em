// Package config builds the list of repositories to back up from the config
// file, flags and environment variables. It reports every problem at once, so
// the user can fix them all in one go.
package config

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/alexycodes/go-git-em/internal/schedule"
)

// DefaultTimeout is the timeout when neither the repository nor the defaults
// section sets one.
const DefaultTimeout = 30 * time.Minute

// DefaultParallel is how many repositories to back up or check at once when
// neither a flag nor the config file says.
const DefaultParallel = 4

// DefaultFile is the config file read from the current directory when no
// other is given, and no repository comes from flags either.
const DefaultFile = "go-git-em.yaml"

// File is a config file as written.
type File struct {
	// Parallel is how many repositories to back up or check at once, or nil
	// if it isn't set. --parallel wins over it.
	Parallel *int `yaml:"parallel"`
	// Defaults apply to every repository that doesn't set the field itself.
	Defaults     Settings `yaml:"defaults"`
	Repositories []Repo   `yaml:"repositories"`

	// Path is the file's absolute path. Relative paths in the file resolve
	// against its directory.
	Path string `yaml:"-"`
}

// Settings are the fields a repository can set itself or take from defaults.
// An empty string or a nil pointer isn't set.
type Settings struct {
	Schedule     string         `yaml:"schedule"`
	Retention    *int           `yaml:"retention"`
	Timeout      *time.Duration `yaml:"timeout"`
	SSHKey       string         `yaml:"ssh_key"`
	TestRestore  *bool          `yaml:"test_restore"`
	PullRequests *bool          `yaml:"pull_requests"`
}

// Repo is one repository as written in the file, or as given with --input.
type Repo struct {
	Input  string `yaml:"input"`
	Output string `yaml:"output"`
	// Ping isn't in Settings: with one URL in defaults, a healthy repository's
	// pings would hide a failing one.
	Ping     string `yaml:"ping"`
	Settings `yaml:",inline"`
}

// Repository is one repository to back up, with every setting resolved.
type Repository struct {
	Input        string        `yaml:"input"`              // a URL, or an absolute local path
	Output       string        `yaml:"output"`             // absolute
	Schedule     string        `yaml:"schedule,omitempty"` // "" if none: only the cron command needs one
	Retention    int           `yaml:"retention"`          // snapshots to keep; 0, the default, keeps all
	Timeout      time.Duration `yaml:"timeout"`            // for one backup run
	SSHKey       string        `yaml:"ssh_key,omitempty"`  // absolute, or "" to leave it to OpenSSH
	TestRestore  bool          `yaml:"test_restore"`       // restore each new snapshot before keeping it; on by default
	PullRequests bool          `yaml:"pull_requests"`      // keep the forges' review refs in snapshots; off by default
	Ping         string        `yaml:"ping,omitempty"`     // URL to call after each successful backup, or "": a secret, see RedactPing
}

// Options are the values from flags and environment variables, and what
// Resolve needs to know about the process.
type Options struct {
	// Input is the repository from --input, added after the file's, or nil.
	// Its relative paths resolve against WorkDir.
	Input *Repo
	// SSHKey (--ssh-key) replaces defaults.ssh_key. It resolves against WorkDir.
	// SSHKeyLabel names it in problems.
	SSHKey, SSHKeyLabel string
	// Cron is the cron command, which needs a schedule for every repository.
	// Offline is a command that connects nowhere, so ssh_key isn't checked:
	// keys are checked only where they're used.
	Cron, Offline bool
	// WorkDir is the absolute current directory. Home is the home directory,
	// for "~/": $HOME, or on Windows %USERPROFILE% without it.
	WorkDir, Home string
}

// Error lists every problem found in the configuration.
type Error struct {
	Problems []string
}

func (e *Error) Error() string {
	if len(e.Problems) == 1 {
		return e.Problems[0]
	}
	return fmt.Sprintf("%d problems: %s", len(e.Problems), strings.Join(e.Problems, "; "))
}

// Load reads and decodes the config file at path. Unknown keys are errors, so
// a typo such as "retension" doesn't silently fall back to the default.
// Problems in the file's content are reported as an *Error.
func Load(path string) (*File, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	f := &File{Path: abs}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(f); err != nil && !errors.Is(err, io.EOF) { // io.EOF: an empty file
		return nil, decodeError(path, err)
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, &Error{Problems: []string{path + ": holds more than one YAML document"}}
	}
	return f, nil
}

var (
	unknownKey = regexp.MustCompile(`^(line \d+): field (.+) not found in type \S+$`)
	// Go types in yaml's messages, in words.
	typeNames = strings.NewReplacer(
		"[]config.Repo", "a list of repositories",
		"config.Repo", "a repository",
		"config.Settings", "a set of defaults",
		"config.File", "a config file",
		"time.Duration", "a duration such as 30m",
	)
)

// decodeError turns a yaml error into an *Error with one problem per message.
func decodeError(path string, err error) error {
	var typeErr *yaml.TypeError
	if !errors.As(err, &typeErr) {
		return &Error{Problems: []string{path + ": " + strings.TrimPrefix(err.Error(), "yaml: ")}}
	}
	problems := make([]string, len(typeErr.Errors))
	for i, msg := range typeErr.Errors {
		msg = unknownKey.ReplaceAllString(msg, `$1: unknown key "$2"`)
		problems[i] = path + ": " + typeNames.Replace(msg)
	}
	return &Error{Problems: problems}
}

// Resolve returns the repositories to back up: those in f (which may be nil),
// then opts.Input. Each setting comes from the repository, then the defaults
// section, then the built-in default. Relative paths in f resolve against its
// directory, and those in opts against opts.WorkDir. If anything is wrong, the
// error is an *Error that lists every problem.
func Resolve(f *File, opts Options) ([]Repository, error) {
	if f == nil {
		f = &File{}
	}
	fileDir := filepath.Dir(f.Path)
	if !filepath.IsAbs(fileDir) {
		fileDir = filepath.Join(opts.WorkDir, fileDir)
	}
	r := resolver{home: opts.Home, outputs: map[string]outputUse{}}

	// Checked even if --parallel replaces it, like the settings below.
	if f.Parallel != nil && *f.Parallel < 1 {
		r.addf("parallel must be at least 1, got %d", *f.Parallel)
	}
	r.checkSettings("defaults", f.Defaults)
	// The default key is defaults.ssh_key, or --ssh-key in its place. It's
	// resolved and checked only if some repository uses it.
	keyLabel, keyPath, keyDir := "defaults", f.Defaults.SSHKey, fileDir
	if opts.SSHKey != "" {
		keyLabel, keyPath, keyDir = opts.SSHKeyLabel, opts.SSHKey, opts.WorkDir
	}
	defaultKey, defaultKeyUsed := "", false

	type source struct {
		repo  Repo
		dir   string // relative paths resolve against it
		label string // names the repository in problems
	}
	var sources []source
	for i, repo := range f.Repositories {
		sources = append(sources, source{repo, fileDir, label(fmt.Sprintf("repository %d", i+1), repo.Input)})
	}
	if opts.Input != nil {
		sources = append(sources, source{*opts.Input, opts.WorkDir, label("--input repository", opts.Input.Input)})
	}
	if len(sources) == 0 {
		r.addf("no repositories to back up: list them in a config file, %s in the current directory or one given with --config, or give one with --input and --output", DefaultFile)
	}

	var repos []Repository
	for _, s := range sources {
		repo := Repository{
			Input:        r.input(s.label, s.repo.Input, s.dir),
			Output:       r.output(s.label, s.repo.Output, s.dir),
			Schedule:     cmp.Or(s.repo.Schedule, f.Defaults.Schedule),
			Retention:    *cmp.Or(s.repo.Retention, f.Defaults.Retention, new(0)),
			Timeout:      *cmp.Or(s.repo.Timeout, f.Defaults.Timeout, new(DefaultTimeout)),
			TestRestore:  *cmp.Or(s.repo.TestRestore, f.Defaults.TestRestore, new(true)),
			PullRequests: *cmp.Or(s.repo.PullRequests, f.Defaults.PullRequests, new(false)),
			Ping:         s.repo.Ping,
		}
		r.checkSettings(s.label, s.repo.Settings)
		r.checkPing(s.label, s.repo.Ping)
		if repo.Schedule == "" && opts.Cron {
			r.addf("%s: no schedule: the cron command needs one, on the repository or in defaults (the backup command runs without)", s.label)
		}
		switch {
		case s.repo.SSHKey != "":
			repo.SSHKey = r.path(s.label, "ssh_key", s.repo.SSHKey, s.dir)
			if !opts.Offline {
				r.checkKey(s.label, repo.SSHKey)
			}
		case keyPath != "":
			if !defaultKeyUsed {
				defaultKey, defaultKeyUsed = r.path(keyLabel, "ssh_key", keyPath, keyDir), true
			}
			repo.SSHKey = defaultKey
		}
		repos = append(repos, repo)
	}
	if defaultKeyUsed && !opts.Offline {
		r.checkKey(keyLabel, defaultKey)
	}

	if len(r.problems) > 0 {
		return nil, &Error{Problems: r.problems}
	}
	return repos, nil
}

// resolver collects problems while Resolve works through the configuration.
type resolver struct {
	home     string
	outputs  map[string]outputUse // dirKey of a resolved output → who has it
	problems []string
}

// outputUse is the repository that has an output, and its output as resolved.
type outputUse struct{ label, path string }

func (r *resolver) addf(format string, args ...any) {
	r.problems = append(r.problems, fmt.Sprintf(format, args...))
}

// input returns the input as git should get it: a local path is made
// absolute, and a URL stays as written.
func (r *resolver) input(label, input, dir string) string {
	switch {
	case input == "":
		r.addf("%s: input is required", label)
	case strings.HasPrefix(input, "-"):
		// git gets inputs after "--", but a leading "-" is a mistake either way.
		r.addf("%s: input starts with \"-\", which git would read as an option", label)
	case isLocal(input):
		return r.path(label, "input", input, dir)
	case badPort(input):
		r.addf("%s: input has a port that isn't a number: a \"/\" in a password must be written %%2F", label)
	}
	return input
}

// output returns the absolute output directory, and checks that no other
// repository has it.
func (r *resolver) output(label, output, dir string) string {
	if output == "" {
		r.addf("%s: output is required", label)
		return ""
	}
	abs := r.path(label, "output", output, dir)
	if abs == "" {
		return ""
	}
	key := dirKey(abs)
	switch other, ok := r.outputs[key]; {
	case !ok:
		r.outputs[key] = outputUse{label, abs}
	case other.path == abs:
		r.addf("%s: output %s is already used by %s", label, abs, other.label)
	default:
		r.addf("%s: output %s is the same directory as %s, already used by %s", label, abs, other.path, other.label)
	}
	return abs
}

// caseInsensitive is whether file names usually ignore case here. Then two
// outputs that differ only in case are the same directory.
var caseInsensitive = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// dirKey returns a key that's the same for two paths to the same directory:
// symlinks in the part of path that exists are resolved, and where file names
// usually ignore case, the key is in lower case.
func dirKey(path string) string {
	key := path
	for dir, rest := path, ""; ; {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			key = filepath.Join(real, rest)
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
	if caseInsensitive {
		key = strings.ToLower(key)
	}
	return key
}

// path returns p as an absolute path: "~/" (or "~\" on Windows) expands to the
// home directory, and a relative path resolves against dir. On Windows, a path
// from the root ("\backups") is on dir's drive. It returns "" for an empty p,
// if "~/" can't be expanded, or for a path relative to a drive's current
// directory ("D:backups"), which would depend on the process.
func (r *resolver) path(label, key, p, dir string) string {
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~"+string(filepath.Separator)) {
		if r.home == "" {
			r.addf("%s: %s %q: can't expand ~ because %s", label, key, p, noHome())
			return ""
		}
		p = filepath.Join(r.home, p[1:])
	}
	switch {
	case filepath.IsAbs(p):
	case filepath.VolumeName(p) != "": // only on Windows
		vol := filepath.VolumeName(p)
		r.addf(`%s: %s %q: write %s: without a \ after the drive, the path depends on that drive's current directory`, label, key, p, vol+`\`+p[len(vol):])
		return ""
	case os.IsPathSeparator(p[0]): // only on Windows: elsewhere, the path is absolute
		p = filepath.VolumeName(dir) + p
	default:
		p = filepath.Join(dir, p)
	}
	return filepath.Clean(p)
}

// noHome says why Options.Home is empty.
func noHome() string {
	if runtime.GOOS == "windows" {
		return "neither HOME nor USERPROFILE is set"
	}
	return "HOME isn't set"
}

// checkSettings checks the values s sets, whether or not they end up used, so
// a config that works with one command works with the others.
func (r *resolver) checkSettings(label string, s Settings) {
	if s.Schedule != "" {
		if _, err := schedule.Parse(s.Schedule); err != nil {
			r.addf("%s: schedule %q: %v", label, s.Schedule, err)
		}
	}
	if s.Retention != nil && *s.Retention < 0 {
		r.addf("%s: retention must be 0 or more, got %d", label, *s.Retention)
	}
	if s.Timeout != nil && *s.Timeout <= 0 {
		r.addf("%s: timeout must be more than 0, got %v", label, *s.Timeout)
	}
}

// checkPing checks that ping, if set, is an absolute http or https URL.
func (r *resolver) checkPing(label, ping string) {
	if ping == "" {
		return
	}
	u, err := url.Parse(ping)
	// url.Parse accepts a space, which would go out as is and break the request.
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || strings.Contains(ping, " ") {
		// Without err, which can quote a part of the URL.
		r.addf("%s: ping isn't a valid http:// or https:// URL (not shown here, as it can hold a secret)", label)
	}
}

// checkKey checks that key, a resolved ssh_key, is a readable regular file
// whose permissions OpenSSH accepts (see ownedByMe).
func (r *resolver) checkKey(label, key string) {
	if key == "" {
		return // "~/" couldn't be expanded, already reported
	}
	info, err := os.Stat(key)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		r.addf("%s: ssh_key %s doesn't exist", label, key)
	case err != nil:
		r.addf("%s: ssh_key: %v", label, err)
	case !info.Mode().IsRegular():
		r.addf("%s: ssh_key %s isn't a regular file", label, key)
	case info.Mode().Perm()&0o077 != 0 && ownedByMe(info):
		r.addf("%s: ssh_key %s has permissions %04o, and OpenSSH refuses a private key that other users can access: run chmod 600 %s",
			label, key, info.Mode().Perm(), key)
	default:
		f, err := os.Open(key)
		if err != nil {
			if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
				err = pathErr.Err
			}
			r.addf("%s: ssh_key %s can't be read: %v", label, key, err)
			return
		}
		_ = f.Close() // opened read-only: nothing to lose
	}
}

// label names a repository in problems: what, then its input if it has one,
// without credentials.
func label(what, input string) string {
	if input == "" {
		return what
	}
	return what + " (" + Redact(input) + ")"
}

// Redact hides credentials in a URL input, for logs and messages. For http,
// https, ftp and ftps it replaces the whole user part, since a token can be
// the user name on its own. For other schemes, such as ssh, it keeps the user
// name and replaces a password. Other inputs come back unchanged.
func Redact(input string) string {
	before, secret, after := splitSecret(input)
	if secret == "" {
		return input
	}
	return before + "xxxxx" + after
}

// CredentialReplacements returns old, new pairs for strings.NewReplacer that
// hide input's credentials in text that quotes it, or nil if it has none.
// Besides the whole input, they hide the credentials, and the password alone,
// wherever "@<host>" follows them, as in a URL quoted without its scheme or
// cut short. Anchored on the host, they can't rewrite ordinary text. A text
// cut inside the credentials still shows their end.
func CredentialReplacements(input string) []string {
	_, secret, _ := splitSecret(input)
	if secret == "" {
		return nil
	}
	user, _, host, _ := userinfo(input)
	pairs := []string{input, Redact(input), secret + "@" + host, "xxxxx@" + host}
	if _, password, ok := strings.Cut(user, ":"); ok && password != "" && password != secret {
		pairs = append(pairs, password+"@"+host, "xxxxx@"+host)
	}
	return pairs
}

// RedactPing hides everything in a valid ping URL but its scheme and host:
// anyone who knows the rest can ping.
func RedactPing(ping string) string {
	scheme, rest, ok := strings.Cut(ping, "://")
	if !ok {
		return "" // not set
	}
	host, path := rest, ""
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		host, path = rest[:i], rest[i:]
	}
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		host = "xxxxx" + host[i:]
	}
	if path != "" && path != "/" {
		path = "/xxxxx"
	}
	return scheme + "://" + host + path
}

// splitSecret splits a URL input around its credentials: the whole user part
// for http, https, ftp and ftps, the password for other schemes.
func splitSecret(input string) (before, secret, after string) {
	user, start, _, ok := userinfo(input)
	if !ok {
		return input, "", ""
	}
	end := start + len(user)
	if !isWeb(input) {
		colon := strings.IndexByte(user, ':')
		if colon < 0 {
			return input, "", "" // a user name, not a secret
		}
		start += colon + 1
	}
	return input[:start], input[start:end], input[end:]
}

// userinfo returns the user part of a URL input, "user" or "user:password",
// where it starts, and the host after it. ok is false if there is none.
func userinfo(input string) (user string, start int, host string, ok bool) {
	if !isURL(input) {
		return "", 0, "", false
	}
	scheme, rest, _ := strings.Cut(input, "://")
	authority, _, _ := strings.Cut(rest, "/")
	at := strings.LastIndexByte(authority, '@')
	// ssh takes an IPv6 address without brackets: "ssh://git@::1/a.git".
	bareIPv6 := !isWeb(input) && (at >= 0 || strings.HasPrefix(authority, ":"))
	if p, ok := port(input); ok && !isNumber(p) && !bareIPv6 {
		// More likely the start of a password with a "/" in it: git would read
		// it as the port, and the password mustn't show.
		at = strings.LastIndexByte(rest, '@')
	}
	if at < 0 {
		return "", 0, "", false
	}
	host, _, _ = strings.Cut(rest[at+1:], "/")
	return rest[:at], len(scheme) + len("://"), host, true
}

// port returns the port of a URL input, as git would read it. ok is false if
// there is none.
func port(input string) (port string, ok bool) {
	_, rest, _ := strings.Cut(input, "://")
	host, _, _ := strings.Cut(rest, "/")
	host = host[strings.LastIndexByte(host, '@')+1:]
	if strings.HasPrefix(host, "[") { // an IPv6 address
		_, host, _ = strings.Cut(host, "]")
	}
	_, port, ok = strings.Cut(host, ":")
	return port, ok
}

func isNumber(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

// badPort reports whether a URL input has a port that isn't a number. An empty
// one is valid. Outside web URLs, only the start of a password counts: ssh may
// take the rest, such as an IPv6 address without brackets.
func badPort(input string) bool {
	p, _ := port(input)
	if p == "" || isNumber(p) {
		return false
	}
	_, secret, _ := splitSecret(input)
	return isWeb(input) || strings.Contains(secret, "/")
}

// isWeb reports whether input is a URL that git reads through curl, with a
// user part that is all secret: a token can be the user name on its own.
func isWeb(input string) bool {
	scheme, _, ok := strings.Cut(input, "://")
	return ok && slices.Contains([]string{"http", "https", "ftp", "ftps"}, strings.ToLower(scheme))
}

// isLocal reports whether git reads input as a local path: it isn't a URL
// ("scheme://…"), and it isn't scp-like ("host:path", a colon before any
// slash) unless it starts with a drive ("C:\…"). These are git's own rules
// (is_url and url_is_local_not_ssh in connect.c).
func isLocal(input string) bool {
	if isURL(input) {
		return false
	}
	colon := strings.IndexByte(input, ':')
	slash := strings.IndexByte(input, '/')
	return colon < 0 || (slash >= 0 && slash < colon) || (drives && hasDrive(input))
}

// drives is whether paths can start with a drive letter, as on Windows.
var drives = runtime.GOOS == "windows"

// hasDrive reports whether s starts with a drive letter and a colon.
func hasDrive(s string) bool {
	return len(s) >= 2 && s[1] == ':' && ('a' <= s[0] && s[0] <= 'z' || 'A' <= s[0] && s[0] <= 'Z')
}

// isURL reports whether s starts with "scheme://", where the scheme is a
// letter followed by letters, digits, "+", "-" or ".".
func isURL(s string) bool {
	scheme, rest, ok := strings.Cut(s, ":")
	if !ok || scheme == "" || !strings.HasPrefix(rest, "//") {
		return false
	}
	for i, c := range scheme {
		letter := 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
		other := '0' <= c && c <= '9' || c == '+' || c == '-' || c == '.'
		if !letter && (i == 0 || !other) {
			return false
		}
	}
	return true
}
