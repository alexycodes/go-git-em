// Package gitcmd runs git. It is the only package that starts programs, so git
// and its helpers always get the same environment, terminal isolation and
// cancellation.
package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultWaitDelay is how long a cancelled command gets to exit once asked to,
// and how long Run waits for output pipes that a leftover helper holds open.
const DefaultWaitDelay = 5 * time.Second

// stderrTail is how much of the end of git's stderr is kept.
const stderrTail = 4 << 10

// Runner runs git commands. The zero value runs "git" from PATH with the
// process environment. A Runner is safe for concurrent use.
type Runner struct {
	// Path is the git program. Empty means "git", looked up on PATH.
	Path string
	// Env is the environment git starts from, as KEY=value pairs.
	// nil means the process environment.
	Env []string
	// SSHKey is a private key file for ssh inputs. Empty leaves the choice of
	// key to OpenSSH and the user's own configuration.
	SSHKey string
	// WaitDelay overrides DefaultWaitDelay when positive.
	WaitDelay time.Duration
}

// Run runs git with args in dir ("" means the current directory) and returns
// its standard output. When ctx is done, git and its helpers are asked to stop
// (SIGTERM, or Ctrl-Break on Windows), then killed after the wait delay. If git
// fails or can't start, the error is an *Error, and the output is whatever git
// wrote before that.
func (r *Runner) Run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	stdout, _, err := r.RunStderr(ctx, dir, args...)
	return stdout, err
}

// RunStderr is Run, and also returns the end of git's stderr: git can succeed
// with a warning that matters.
func (r *Runner) RunStderr(ctx context.Context, dir string, args ...string) (stdout []byte, stderr string, err error) {
	path := r.Path
	if path == "" {
		path = "git"
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = dir
	cmd.Env = r.environ()
	// Stdin stays nil, which connects it to the null device: nothing can be typed in.
	var out bytes.Buffer
	tail := &tailWriter{max: stderrTail}
	cmd.Stdout = &out
	cmd.Stderr = tail
	cmd.WaitDelay = r.waitDelay()
	g := isolate(cmd)

	err = cmd.Start()
	if err == nil {
		if err = g.started(); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		} else {
			err = cmd.Wait()
		}
		// Helpers that outlived git, such as one that ignored the stop.
		g.kill()
	}
	if err != nil {
		if ctx.Err() != nil {
			// Report the timeout or cancellation, not the signal that ended git.
			err = ctx.Err()
		}
		err = &Error{Args: args, Err: err, Stderr: tail.String()}
	}
	return out.Bytes(), tail.String(), err
}

func (r *Runner) waitDelay() time.Duration {
	if r.WaitDelay > 0 {
		return r.WaitDelay
	}
	return DefaultWaitDelay
}

// WithEnv returns a copy of r whose git also gets kv, KEY=value pairs that
// override the same keys in r's environment. Those that Run always sets,
// such as GIT_TERMINAL_PROMPT, still win.
func (r *Runner) WithEnv(kv ...string) *Runner {
	c := *r
	c.Env = append(slices.Clip(r.baseEnv()), kv...)
	return &c
}

// baseEnv returns the environment git starts from: Env, or the process
// environment.
func (r *Runner) baseEnv() []string {
	if r.Env == nil {
		return os.Environ()
	}
	return r.Env
}

// Version returns git's version, such as "2.47.3" or "2.39.5 (Apple Git-154)".
func (r *Runner) Version(ctx context.Context) (string, error) {
	out, err := r.Run(ctx, "", "version")
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(strings.TrimSpace(string(out)), "git version "), nil
}

// MinVersion is the oldest git that takes every option go-git-em passes:
// "git fetch --no-auto-maintenance" came in 2.29. ci.yml runs the tests with it.
const MinVersion = "2.29"

// majorMinor matches the start of a version: "2.39" in "2.39.5 (Apple
// Git-154)" or "2.47" in "2.47.1.windows.1".
var majorMinor = regexp.MustCompile(`^(\d+)\.(\d+)`)

// TooOld reports whether version, as Version returns it, is older than
// MinVersion. known is false if version doesn't start with a readable
// major.minor.
func TooOld(version string) (old, known bool) {
	v, ok := parseVersion(version)
	if !ok {
		return false, false
	}
	minimum, _ := parseVersion(MinVersion)
	return slices.Compare(v, minimum) < 0, true
}

// parseVersion returns the major and minor numbers at the start of version.
func parseVersion(version string) ([]int, bool) {
	m := majorMinor.FindStringSubmatch(version)
	if m == nil {
		return nil, false
	}
	major, err1 := strconv.Atoi(m[1])
	minor, err2 := strconv.Atoi(m[2])
	return []int{major, minor}, err1 == nil && err2 == nil
}

// repositoryVars are the variables that point git at a repository, or at parts
// of one, as in a hook's environment: those that git rev-parse --local-env-vars
// lists, but GIT_CONFIG_COUNT and GIT_CONFIG_PARAMETERS, which hold settings.
var repositoryVars = []string{
	"GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_COMMON_DIR",
	"GIT_CONFIG",
	"GIT_DIR",
	"GIT_GRAFT_FILE",
	"GIT_IMPLICIT_WORK_TREE",
	"GIT_INDEX_FILE",
	"GIT_INTERNAL_SUPER_PREFIX", // before git 2.40
	"GIT_NO_REPLACE_OBJECTS",
	"GIT_OBJECT_DIRECTORY",
	"GIT_PREFIX",
	"GIT_REPLACE_REF_BASE",
	"GIT_SHALLOW_FILE",
	"GIT_WORK_TREE",
}

// environ returns git's environment: the base environment, without the
// variables that could make git use another repository, plus the settings that
// keep git and its helpers from ever waiting for input. Later entries override
// earlier ones with the same key.
func (r *Runner) environ() []string {
	base := slices.DeleteFunc(slices.Clone(r.baseEnv()), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return slices.Contains(repositoryVars, key)
	})
	env := append(base,
		// No username or password prompt on the terminal...
		"GIT_TERMINAL_PROMPT=0",
		// ...and no askpass program either. An empty GIT_ASKPASS also stops git
		// from falling back to core.askPass and SSH_ASKPASS.
		"GIT_ASKPASS=",
		// OpenSSH would otherwise start SSH_ASKPASS when DISPLAY is set, since
		// it has no terminal to prompt on.
		"SSH_ASKPASS_REQUIRE=never",
		// Git Credential Manager: no windows.
		"GCM_INTERACTIVE=never",
		// git's messages in the logs are always in English.
		"LC_ALL=C",
	)
	if r.SSHKey != "" {
		sshBase := lookupEnv(base, "GIT_SSH_COMMAND")
		if sshBase == "" {
			sshBase = "ssh"
		}
		env = append(env, "GIT_SSH_COMMAND="+sshCommand(sshBase, r.SSHKey))
	}
	return env
}

// lookupEnv returns the last value of key in env, or "".
func lookupEnv(env []string, key string) string {
	for _, kv := range slices.Backward(env) {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

// Error is a git command that failed, or couldn't start.
type Error struct {
	Args   []string // git's arguments
	Err    error    // the exit status, the context's error, or why git couldn't start
	Stderr string   // the end of git's stderr
}

func (e *Error) Error() string {
	msg := "git " + strings.Join(e.Args, " ") + ": " + e.Err.Error()
	if e.Stderr != "" {
		msg += ": " + e.Stderr
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

// ExitCode returns git's exit code, or -1 if there is none: git couldn't
// start, was killed by a signal, or was stopped because the context ended.
func (e *Error) ExitCode() int {
	if exitErr, ok := errors.AsType[*exec.ExitError](e.Err); ok {
		return exitErr.ExitCode()
	}
	return -1
}

// ExitCode returns the exit code of the git command err is about: 0 for nil,
// and -1 for an error that isn't an *Error.
func ExitCode(err error) int {
	var gitErr *Error
	switch {
	case err == nil:
		return 0
	case errors.As(err, &gitErr):
		return gitErr.ExitCode()
	}
	return -1
}

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	max       int
	buf       []byte
	truncated bool
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if over := len(w.buf) - w.max; over > 0 {
		w.buf = slices.Clone(w.buf[over:])
		w.truncated = true
	}
	return len(p), nil
}

// String returns the kept text without trailing white space. If the start
// was cut off, it begins with "...". The partial first line is dropped,
// unless it's the only line: that's the end of git's last message.
func (w *tailWriter) String() string {
	s := strings.TrimRight(string(w.buf), " \t\r\n")
	if !w.truncated {
		return s
	}
	if _, after, ok := strings.Cut(s, "\n"); ok {
		return "...\n" + after
	}
	// The cut may have split a multi-byte character.
	return "..." + strings.ToValidUTF8(s, "")
}
