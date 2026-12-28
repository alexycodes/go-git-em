package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/alexycodes/go-git-em/internal/config"
	"github.com/alexycodes/go-git-em/internal/gitcmd"
	"github.com/alexycodes/go-git-em/internal/shtest"
)

// aRepo returns the shortest valid backup command: one repository from flags,
// in a temporary directory. Its input doesn't exist, so its backup fails.
func aRepo(t *testing.T) []string {
	t.Helper()
	return append([]string{"backup"}, repoFlags(t)...)
}

// aDaemon is aRepo for the cron command.
func aDaemon(t *testing.T) []string {
	t.Helper()
	return append(append([]string{"cron"}, repoFlags(t)...), "--schedule", "0 0 * * *")
}

func repoFlags(t *testing.T) []string {
	t.Helper()
	dir := t.TempDir()
	return []string{"--input", filepath.Join(dir, "src"), "--output", filepath.Join(dir, "out")}
}

func TestRun(t *testing.T) {
	t.Chdir(t.TempDir()) // no go-git-em.yaml there
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string // substring of stdout; "" means stdout must be empty
		wantStderr string // substring of stderr; "" means stderr must be empty
	}{
		{"no command", nil, exitUsage, "", "Usage of go-git-em: <command> [flags]\n"},
		{"help", []string{"-h"}, exitOK, "", "\n  validate  validate the config and git"},
		{"help with two dashes", []string{"--help"}, exitOK, "", "\n  cron      back up each repository on its schedule"},
		{"unknown command", []string{"restore"}, exitUsage, "", "unknown command \"restore\"\nUsage of go-git-em:"},
		{"flag before the command", []string{"-config", "x.yaml", "backup"}, exitUsage, "", "flags go after a command: -config\n"},
		{"flag before the command, its value hidden", []string{"--ping=https://ping.example.com/token", "backup"}, exitUsage, "", "flags go after a command: --ping\n"},
		{"version", []string{"version"}, exitOK, "go-git-em ", ""},
		{"version flag", []string{"--version"}, exitOK, "go-git-em ", ""},
		{"version flag with one dash", []string{"-version"}, exitOK, "go-git-em ", ""},
		{"version has no flags", []string{"version", "-h"}, exitOK, "", "Usage of go-git-em version: print the version.\n"},
		{"version takes no argument", []string{"version", "now"}, exitUsage, "", `unexpected argument "now"`},
		{"command help", []string{"backup", "-h"}, exitOK, "", "Usage of go-git-em backup: back up every repository once, then exit.\n"},
		{"command help writes two dashes", []string{"cron", "-h"}, exitOK, "", "\n  --run-on-start\n"},
		{"command help lists the variables", []string{"validate", "-h"}, exitOK, "", "GGE_LOG_LEVEL"},
		{"unknown flag", []string{"backup", "-nope"}, exitUsage, "", "flag provided but not defined: -nope"},
		{"backup ignores schedules", []string{"backup", "--schedule", "0 0 * * *"}, exitUsage, "", "flag provided but not defined: -schedule"},
		{"only cron backs up at startup", []string{"backup", "--run-on-start=false"}, exitUsage, "", "flag provided but not defined: -run-on-start"},
		{"validate runs no backups", []string{"validate", "--run-on-start=false"}, exitUsage, "", "flag provided but not defined: -run-on-start"},
		{"validate can't be scheduled", []string{"validate", "--schedule", "0 0 * * *"}, exitUsage, "", "flag provided but not defined: -schedule"},
		{"validate has no --retention", []string{"validate", "--retention", "3"}, exitUsage, "", "flag provided but not defined: -retention"},
		{"validate has no --ssh-key", []string{"validate", "--ssh-key", "key"}, exitUsage, "", "flag provided but not defined: -ssh-key"},
		{"validate has no --ping", []string{"validate", "--ping", "https://ping.example.com/token"}, exitUsage, "", "flag provided but not defined: -ping"},
		{"validate does nothing in parallel", []string{"validate", "--parallel", "2"}, exitUsage, "", "flag provided but not defined: -parallel"},
		{"validate's help lists the other variables it reads", []string{"validate", "-h"}, exitOK, "", "\nGGE_PARALLEL, GGE_PING, GGE_RETENTION, GGE_SCHEDULE, GGE_SSH_KEY.\n"},
		{"help says where parallel's default comes from", []string{"cron", "-h"}, exitOK, "", "running at once (default: the config file's parallel, else 4)\n"},
		{"help lists check", []string{"-h"}, exitOK, "", "\n  check     check the snapshots and mirrors already backed up"},
		{"check has --full", []string{"check", "-h"}, exitOK, "", "\n  --full\n"},
		{"only check has --full", []string{"backup", "--full"}, exitUsage, "", "flag provided but not defined: -full"},
		{"check ignores schedules", []string{"check", "--schedule", "0 0 * * *"}, exitUsage, "", "flag provided but not defined: -schedule"},
		{"check prunes nothing", []string{"check", "--retention", "3"}, exitUsage, "", "flag provided but not defined: -retention"},
		{"check connects nowhere", []string{"check", "--ssh-key", "key"}, exitUsage, "", "flag provided but not defined: -ssh-key"},
		{"check pings nothing", []string{"check", "--ping", "https://ping.example.com/token"}, exitUsage, "", "flag provided but not defined: -ping"},
		{"dry run", append(aRepo(t), "--dry-run"), exitFail, "", "level=WARN msg=\"dry run: nothing is backed up or deleted\"\n"},
		{"a failed dry run", append(aRepo(t), "--dry-run"), exitFail, "", `level=ERROR msg="some dry runs failed" failed=1 repositories=1`},
		{"cron has no dry run", []string{"cron", "--dry-run"}, exitUsage, "", "flag provided but not defined: -dry-run"},
		{"check has no dry run", []string{"check", "--dry-run"}, exitUsage, "", "flag provided but not defined: -dry-run"},
		{"validate has no dry run", []string{"validate", "--dry-run"}, exitUsage, "", "flag provided but not defined: -dry-run"},
		{"positional argument", []string{"backup", "now"}, exitUsage, "", `unexpected argument "now"`},
		{"unknown command with credentials", []string{"https://me:secret@example.com/a.git"}, exitUsage, "", "unknown command \"https://xxxxx\"\n"},
		{"positional argument with credentials", []string{"backup", "https://me:sec/ret@example.com/a.git"}, exitUsage, "", "unexpected argument \"https://xxxxx\"\n"},
		{"positional ping URL", []string{"backup", "https://ping.example.com/token"}, exitUsage, "", "unexpected argument \"https://xxxxx\"\n"},
		{"bad log level", []string{"backup", "--log-level", "loud"}, exitUsage, "", `invalid value "loud" for flag -log-level: must be one of debug, info, warn, error`},
		{"bad log format", []string{"backup", "--log-format", "xml"}, exitUsage, "", `invalid value "xml" for flag -log-format: must be one of text, json`},
		{"parallel 0", []string{"cron", "--parallel", "0"}, exitUsage, "", `invalid value "0" for flag -parallel: must be at least 1`},
		{"parallel not a number", []string{"backup", "--parallel", "many"}, exitUsage, "", `invalid value "many" for flag -parallel: must be a whole number`},
		{"input without output", []string{"backup", "--input", "src"}, exitUsage, "", "--input needs --output\n"},
		{"output without input", []string{"backup", "--output", "out"}, exitUsage, "", "--output needs --input: it applies only to the --input repository\n"},
		{"schedule without input", []string{"cron", "--schedule", "0 0 * * *"}, exitUsage, "", "--schedule needs --input"},
		{"retention without input", []string{"backup", "--retention", "3"}, exitUsage, "", "--retention needs --input"},
		{"ping without input", []string{"cron", "--ping", "https://ping.example.com/token"}, exitUsage, "", "--ping needs --input: it applies only to the --input repository\n"},
		{"no repositories", []string{"backup"}, exitUsage, "", `level=ERROR msg="invalid config" problem="no repositories to back up`},
		{"cron needs a schedule", []string{"cron", "--input", "src", "--output", "out"}, exitUsage, "", `problem="--input repository (src): no schedule: the cron command needs one`},
		{"bad schedule", []string{"cron", "--input", "src", "--output", "out", "--schedule", "* * *"}, exitUsage, "", `schedule \"* * *\": expected exactly 5 fields, found 3`},
		{"negative retention", append(aRepo(t), "--retention", "-1"), exitUsage, "", "retention must be 0 or more, got -1"},
		{"bad ping", append(aRepo(t), "--ping", "ping.example.com/token"), exitUsage, "", "): ping isn't a valid http:// or https:// URL"},
		{"missing config file", []string{"backup", "--config", "testdata/nope.yaml"}, exitUsage, "", `msg="can't read the config file" err="open `},
		{"flags with one dash", []string{"backup", "-input", "src", "-output", "out", "-retention", "-1"}, exitUsage, "", "retention must be 0 or more, got -1"},
		{"logs git version", aRepo(t), exitFail, "", `level=INFO msg="found git" version=`},
		{"a failed backup", aRepo(t), exitFail, "", `result=failed pruned=0 duration=`},
		{"failures are counted", aRepo(t), exitFail, "", `level=ERROR msg="some backups failed" failed=1 repositories=1`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := runWith(t, tt.args, nil)
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			checkOutput(t, "stdout", stdout, tt.wantStdout)
			checkOutput(t, "stderr", stderr, tt.wantStderr)
		})
	}
}

// A command that run has no case for fails, rather than start the daemon.
func TestRunUnimplementedCommand(t *testing.T) {
	old := commands
	t.Cleanup(func() { commands = old })
	commands = append(slices.Clone(old), command{name: "new"})
	code, _, stderr := runWith(t, append([]string{"new"}, repoFlags(t)...), nil)
	if code != exitFail {
		t.Errorf("exit code = %d, want %d", code, exitFail)
	}
	checkOutput(t, "stderr", stderr, `level=ERROR msg="this command isn't implemented" command=new`)
}

func TestRunEnv(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name       string
		args       []string
		env        map[string]string
		wantCode   int
		wantStderr string // substring of stderr
	}{
		{
			name:       "a variable sets a flag",
			args:       aRepo(t),
			env:        map[string]string{"GGE_LOG_FORMAT": "json"},
			wantCode:   exitFail,
			wantStderr: `"msg":"found git"`,
		},
		{
			name:       "the command line wins, so a bad variable doesn't matter",
			args:       append(aRepo(t), "--log-format", "text"),
			env:        map[string]string{"GGE_LOG_FORMAT": "xml"},
			wantCode:   exitFail,
			wantStderr: `level=INFO msg="found git"`,
		},
		{
			name:       "a repository from variables alone",
			args:       []string{"backup"},
			env:        map[string]string{"GGE_INPUT": filepath.Join(dir, "src"), "GGE_OUTPUT": filepath.Join(dir, "out")},
			wantCode:   exitFail,
			wantStderr: "msg=backup output=" + filepath.Join(dir, "out"),
		},
		{
			name:       "an empty variable isn't set",
			args:       aRepo(t),
			env:        map[string]string{"GGE_LOG_FORMAT": ""},
			wantCode:   exitFail,
			wantStderr: `level=INFO msg="found git"`,
		},
		{
			name:       "a command ignores the variables of flags it doesn't take",
			args:       aRepo(t),
			env:        map[string]string{"GGE_SCHEDULE": "bad", "GGE_RUN_ON_START": "maybe"},
			wantCode:   exitFail,
			wantStderr: "result=failed",
		},
		{
			name:       "version ignores the variables",
			args:       []string{"version"},
			env:        map[string]string{"GGE_RETENTION": "many"},
			wantCode:   exitOK,
			wantStderr: "",
		},
		{
			name:       "invalid values are reported by variable",
			args:       aDaemon(t),
			env:        map[string]string{"GGE_PARALLEL": "0", "GGE_RUN_ON_START": "maybe"},
			wantCode:   exitUsage,
			wantStderr: "invalid value \"0\" for GGE_PARALLEL: must be at least 1\ninvalid value \"maybe\" for GGE_RUN_ON_START: parse error\n",
		},
		{
			name:       "flag combinations count variables",
			args:       []string{"backup"},
			env:        map[string]string{"GGE_OUTPUT": "out"},
			wantCode:   exitUsage,
			wantStderr: "--output needs --input",
		},
		{
			name:       "GGE_DRY_RUN is a dry run",
			args:       aRepo(t),
			env:        map[string]string{"GGE_DRY_RUN": "true"},
			wantCode:   exitFail,
			wantStderr: "dry run: nothing is backed up or deleted",
		},
		{
			name:       "cron refuses GGE_DRY_RUN before it reads the config",
			args:       []string{"cron", "--config", "missing.yaml"},
			env:        map[string]string{"GGE_DRY_RUN": "true"},
			wantCode:   exitUsage,
			wantStderr: "GGE_DRY_RUN is set, but only the backup command has a dry run\n",
		},
		{
			name:       "cron takes a false GGE_DRY_RUN",
			args:       []string{"cron", "--config", "missing.yaml"},
			env:        map[string]string{"GGE_DRY_RUN": "false"},
			wantCode:   exitUsage,
			wantStderr: "can't read the config file",
		},
		{
			name:       "cron rejects an invalid GGE_DRY_RUN",
			args:       aDaemon(t),
			env:        map[string]string{"GGE_DRY_RUN": "maybe"},
			wantCode:   exitUsage,
			wantStderr: "invalid value \"maybe\" for GGE_DRY_RUN: parse error\n",
		},
		{
			name:       "check ignores GGE_DRY_RUN",
			args:       append([]string{"check"}, repoFlags(t)...),
			env:        map[string]string{"GGE_DRY_RUN": "maybe"},
			wantCode:   exitFail,
			wantStderr: "nothing to check",
		},
		{
			name:       "validate ignores GGE_DRY_RUN",
			args:       append([]string{"validate"}, repoFlags(t)...),
			env:        map[string]string{"GGE_DRY_RUN": "maybe"},
			wantCode:   exitOK,
			wantStderr: "found git",
		},
		{
			name:       "validate names the variables of flags it doesn't take",
			args:       []string{"validate"},
			env:        map[string]string{"GGE_OUTPUT": "out", "GGE_SCHEDULE": "0 0 * * *"},
			wantCode:   exitUsage,
			wantStderr: "--output needs --input: it applies only to the --input repository\nGGE_SCHEDULE needs --input: it applies only to the --input repository\n",
		},
		{
			name:       "validate names GGE_SSH_KEY in problems with the key",
			args:       []string{"validate", "--input", "git@example.com:a.git", "--output", "out"},
			env:        map[string]string{"GGE_SSH_KEY": "no_key"},
			wantCode:   exitUsage,
			wantStderr: `problem="GGE_SSH_KEY: ssh_key `,
		},
		{
			name:       "a command that takes --ssh-key names the flag",
			args:       []string{"backup", "--input", "git@example.com:a.git", "--output", "out", "--ssh-key", "no_key"},
			wantCode:   exitUsage,
			wantStderr: `problem="--ssh-key: ssh_key `,
		},
		{
			name:       "validate reports their invalid values",
			args:       []string{"validate"},
			env:        map[string]string{"GGE_LOG_LEVEL": "loud", "GGE_PARALLEL": "0"},
			wantCode:   exitUsage,
			wantStderr: "for GGE_LOG_LEVEL: must be one of debug, info, warn, error\ninvalid value \"0\" for GGE_PARALLEL: must be at least 1\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _, stderr := runWith(t, tt.args, tt.env)
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d; stderr:\n%s", code, tt.wantCode, stderr)
			}
			checkOutput(t, "stderr", stderr, tt.wantStderr)
		})
	}
}

func TestRunValidate(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "cfg.yaml")
	if err := os.WriteFile(cfg, []byte(`parallel: 2
defaults:
  schedule: "0 0 * * *"
  retention: 10
repositories:
  - input: https://example.com/a.git
    output: ./a
    ping: https://me:token@ping.example.com/token
`), 0o644); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	args := []string{"validate", "--config", cfg, "--input", "src", "--output", "out"}
	env := map[string]string{"GGE_SCHEDULE": "0 1 * * *", "GGE_RETENTION": "0", "GGE_SSH_KEY": key, "GGE_PING": "http://127.0.0.1:1/token?a=token", "GGE_PARALLEL": "3"}
	code, stdout, stderr := runWith(t, args, env)
	if code != exitOK {
		t.Fatalf("exit code = %d, want %d; stderr:\n%s", code, exitOK, stderr)
	}
	if strings.Contains(stderr, "WARN") { // it doesn't ping either
		t.Errorf("warnings, with a schedule for every repository:\n%s", stderr)
	}

	var report validateReport
	dec := yaml.NewDecoder(strings.NewReader(stdout))
	dec.KnownFields(true)
	if err := dec.Decode(&report); err != nil {
		t.Fatalf("stdout isn't the YAML report: %v\n%s", err, stdout)
	}
	if report.Git == "" || report.Config != cfg || report.Parallel != 3 {
		t.Errorf("report = git %q, config %q, parallel %d", report.Git, report.Config, report.Parallel)
	}
	want := []config.Repository{
		{Input: "https://example.com/a.git", Output: filepath.Join(dir, "a"), Schedule: "0 0 * * *", Retention: 10, Timeout: 30 * time.Minute, SSHKey: key, TestRestore: true, Ping: "https://xxxxx@ping.example.com/xxxxx"},
		// GGE_RETENTION=0 wins over defaults.retention.
		{Input: filepath.Join(wd, "src"), Output: filepath.Join(wd, "out"), Schedule: "0 1 * * *", Retention: 0, Timeout: 30 * time.Minute, SSHKey: key, TestRestore: true, Ping: "http://127.0.0.1:1/xxxxx"},
	}
	if !reflect.DeepEqual(report.Repositories, want) {
		t.Errorf("repositories =\n%+v\nwant\n%+v", report.Repositories, want)
	}
}

// validate passes a repository without a schedule, which only the cron
// command needs, with a warning. The --input repository's names --schedule.
func TestRunValidateNoSchedule(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(cfg, []byte("repositories:\n  - input: https://example.com/a.git\n    output: a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const (
		inFile = `level=WARN msg="no schedule: the cron command needs one" output=`
		input  = `level=WARN msg="no schedule: the cron command needs one, such as with --schedule" output=`
	)
	repo := []string{"--input", "https://example.com/b.git", "--output", "b"}
	tests := []struct {
		name                string
		args                []string
		wantFile, wantInput int
	}{
		{"config file", []string{"validate", "--config", cfg}, 1, 0},
		{"--input", append([]string{"validate"}, repo...), 0, 1},
		{"both", append([]string{"validate", "--config", cfg}, repo...), 1, 1},
	}
	for _, tt := range tests {
		code, _, stderr := runWith(t, tt.args, nil)
		if code != exitOK {
			t.Errorf("%s: exit code = %d, want %d", tt.name, code, exitOK)
		}
		if f, i := strings.Count(stderr, inFile), strings.Count(stderr, input); f != tt.wantFile || i != tt.wantInput {
			t.Errorf("%s: %d warnings for the file's repositories and %d for --input, want %d and %d:\n%s", tt.name, f, i, tt.wantFile, tt.wantInput, stderr)
		}
	}
}

// A report that can't be printed, as on a full disk, isn't a success.
func TestRunValidateUnwritable(t *testing.T) {
	stdout := writerFunc(func([]byte) (int, error) { return 0, errors.New("no space left on device") })
	var stderr bytes.Buffer
	code := run(t.Context(), append([]string{"validate"}, repoFlags(t)...), func(string) string { return "" }, stdout, &stderr)
	if code != exitFail {
		t.Errorf("exit code = %d, want %d", code, exitFail)
	}
	checkOutput(t, "stderr", stderr.String(), `level=ERROR msg="can't print the report" err="no space left on device"`)
}

// Relative paths need the current directory, which can be deleted under a
// process.
func TestRunNoCurrentDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if err := os.Remove(dir); err != nil {
		t.Skipf("can't delete the current directory: %v", err) // as on Windows
	}
	if wd, err := os.Getwd(); err == nil {
		t.Skipf("the current directory is still %s", wd)
	}
	code, _, stderr := runWith(t, []string{"validate", "--input", "https://example.com/a.git", "--output", "out"}, nil)
	if code != exitFail {
		t.Errorf("exit code = %d, want %d", code, exitFail)
	}
	checkOutput(t, "stderr", stderr, `level=ERROR msg="can't get the current directory" err=`)
}

// A go-git-em.yaml that can't be read is reported, not taken for no file.
func TestRunDefaultConfigUnreadable(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Symlink("nowhere.yaml", config.DefaultFile); err != nil {
		t.Skipf("can't make a symlink: %v", err)
	}
	code, _, stderr := runWith(t, []string{"validate"}, nil)
	if code != exitUsage {
		t.Errorf("exit code = %d, want %d", code, exitUsage)
	}
	checkOutput(t, "stderr", stderr, `msg="can't read the config file" err="open `)
}

func TestRunConfigProblems(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(cfg, []byte(`repositories:
  - input: https://example.com/a.git
    retention: -1
  - input: -x
    output: b
`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runWith(t, []string{"backup", "--config", cfg}, nil)
	if code != exitUsage {
		t.Errorf("exit code = %d, want %d", code, exitUsage)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want it empty", stdout)
	}
	// One log entry per problem, and nothing else: no git check, no backups.
	want := []string{
		`level=ERROR msg="invalid config" problem="repository 1 (https://example.com/a.git): output is required"`,
		`level=ERROR msg="invalid config" problem="repository 1 (https://example.com/a.git): retention must be 0 or more, got -1"`,
		`level=ERROR msg="invalid config" problem="repository 2 (-x): input starts with \"-\", which git would read as an option"`,
	}
	lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
	if len(lines) != len(want) {
		t.Fatalf("stderr has %d lines, want %d:\n%s", len(lines), len(want), stderr)
	}
	for i, line := range lines {
		if !strings.HasSuffix(line, want[i]) {
			t.Errorf("stderr line %d = %q, want it to end with %q", i+1, line, want[i])
		}
	}
}

func TestRunYAMLProblems(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(cfg, []byte("repositories:\n  - input: a\n    output: b\n    retension: 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runWith(t, []string{"backup", "--config", cfg}, nil)
	if code != exitUsage {
		t.Errorf("exit code = %d, want %d", code, exitUsage)
	}
	// Quoting doubles the backslashes of a Windows path.
	checkOutput(t, "stderr", stderr, `msg="invalid config" problem=`+strconv.Quote(cfg+`: line 4: unknown key "retension"`))
}

func TestRunWithoutGit(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, args := range [][]string{aRepo(t), append([]string{"validate"}, repoFlags(t)...)} {
		code, stdout, stderr := runWith(t, args, nil)
		if code != exitUsage {
			t.Errorf("%v: exit code = %d, want %d", args, code, exitUsage)
		}
		checkOutput(t, "stdout", stdout, "")
		checkOutput(t, "stderr", stderr, `msg="go-git-em needs git on PATH"`)
	}

	// version doesn't need git.
	if code, _, _ := runWith(t, []string{"version"}, nil); code != exitOK {
		t.Errorf("version without git: exit code = %d, want %d", code, exitOK)
	}
}

func TestRunGitTooOld(t *testing.T) {
	fakeGit(t, "2.28.0")
	for _, args := range [][]string{aRepo(t), append([]string{"validate"}, repoFlags(t)...)} {
		code, stdout, stderr := runWith(t, args, nil)
		if code != exitUsage {
			t.Errorf("%v: exit code = %d, want %d", args, code, exitUsage)
		}
		checkOutput(t, "stdout", stdout, "")
		checkOutput(t, "stderr", stderr, `level=ERROR msg="go-git-em needs a newer git" version=2.28.0 minimum=`+gitcmd.MinVersion+"\n")
	}
}

// A version go-git-em can't read gets a warning, not an error.
func TestRunGitVersionUnknown(t *testing.T) {
	fakeGit(t, "custom")
	code, stdout, stderr := runWith(t, []string{"validate", "--input", "https://example.com/a.git", "--output", "out"}, nil)
	if code != exitOK || !strings.HasPrefix(stdout, "git: custom\n") {
		t.Errorf("exit code %d, stdout:\n%s", code, stdout)
	}
	checkOutput(t, "stderr", stderr, `level=WARN msg="can't tell whether git is new enough" version=custom minimum=`+gitcmd.MinVersion+"\n")
}

// fakeGit makes PATH hold only a git that prints "git version <version>".
func fakeGit(t *testing.T, version string) {
	t.Helper()
	dir := t.TempDir()
	shtest.Script(t, dir, "git", "echo 'git version "+version+"'\n")
	t.Setenv("PATH", dir)
}

func TestEnvName(t *testing.T) {
	for flag, want := range map[string]string{
		"config":       "GGE_CONFIG",
		"log-level":    "GGE_LOG_LEVEL",
		"run-on-start": "GGE_RUN_ON_START",
		"ssh-key":      "GGE_SSH_KEY",
	} {
		if got := envName(flag); got != want {
			t.Errorf("envName(%q) = %q, want %q", flag, got, want)
		}
	}
}

func TestSetFromEnv(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	a := fs.String("a", "default", "")
	b := fs.String("b", "default", "")
	n := fs.Int("n", 0, "")
	if err := fs.Parse([]string{"-a", "from-flag"}); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GGE_A": "from-env", "GGE_B": "from-env", "GGE_N": "7", "GGE_OTHER": "x"}
	if err := setFromEnv(fs, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	if *a != "from-flag" || *b != "from-env" || *n != 7 {
		t.Errorf("a, b, n = %q, %q, %d; want from-flag, from-env, 7", *a, *b, *n)
	}
	// Variables count as set, for the flag combination checks.
	var set []string
	fs.Visit(func(f *flag.Flag) { set = append(set, f.Name) })
	if want := []string{"a", "b", "n"}; !reflect.DeepEqual(set, want) {
		t.Errorf("set flags = %v, want %v", set, want)
	}
}

// Each command that takes --parallel reads the flag and its variable.
// TestRunParallel checks what run does with them.
func TestParallel(t *testing.T) {
	env := map[string]string{"GGE_PARALLEL": "3"}
	for _, name := range []string{"backup", "cron", "check"} {
		f := newFlags(command{name: name}, io.Discard)
		if err := f.fs.Parse([]string{"--parallel", "2"}); err != nil || f.parallel.value != 2 {
			t.Errorf("%s --parallel 2: parallel = %d, %v; want 2", name, f.parallel.value, err)
		}
		f = newFlags(command{name: name}, io.Discard)
		if err := setFromEnv(f.fs, func(k string) string { return env[k] }); err != nil || f.parallel.value != 3 {
			t.Errorf("%s with GGE_PARALLEL=3: parallel = %d, %v; want 3", name, f.parallel.value, err)
		}
	}
}

// How many repositories run works on at once comes from --parallel, else its
// variable, else the config file, else the default. The fake git never
// finishes, so stopping run interrupts the repositories that had started, and
// skips those still waiting.
func TestRunParallel(t *testing.T) {
	bin := t.TempDir()
	shtest.Script(t, bin, "git", `if [ "$1" = version ]; then echo "git version 2.99.0"; exit; fi
: > "$STARTED/$$"
exec sleep 60
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	const repositories = 5
	tests := []struct {
		name     string
		command  string
		file     string // the config file's parallel line
		variable string
		flags    []string
		want     int
	}{
		{"default", "backup", "", "", nil, 4},
		{"config file", "backup", "parallel: 2\n", "", nil, 2},
		{"variable", "backup", "parallel: 2\n", "3", nil, 3},
		{"flag", "backup", "parallel: 2\n", "3", []string{"--parallel", "1"}, 1},
		{"dry run", "backup", "parallel: 2\n", "", []string{"--dry-run"}, 2},
		{"cron", "cron", "parallel: 2\n", "", nil, 2},
		{"check", "check", "parallel: 2\n", "", nil, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started := t.TempDir() // a file per git that never finishes
			t.Setenv("STARTED", started)
			dir := t.TempDir()
			cfg := tt.file + "defaults:\n  schedule: \"0 0 * * *\"\nrepositories:\n"
			for i := range repositories {
				cfg += fmt.Sprintf("  - input: src\n    output: out%d\n", i)
				// A check runs git only on a mirror's packs.
				pack := filepath.Join(dir, fmt.Sprintf("out%d", i), "mirror.git", "objects", "pack")
				if err := os.MkdirAll(pack, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(pack, "pack-1.idx"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(dir, "cfg.yaml")
			if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				poll(30*time.Second, func() bool {
					entries, err := os.ReadDir(started)
					return err == nil && len(entries) >= tt.want
				})
				cancel()
			}()
			getenv := func(k string) string { return map[string]string{"GGE_PARALLEL": tt.variable}[k] }
			args := append([]string{tt.command, "--config", path, "--log-level", "debug"}, tt.flags...)
			var logs bytes.Buffer
			run(ctx, args, getenv, io.Discard, &logs)
			interrupted := strings.Count(logs.String(), " result=interrupted ")
			waiting := strings.Count(logs.String(), " result=skipped reason=interrupted\n")
			if interrupted != tt.want || waiting != repositories-tt.want {
				t.Errorf("%d repositories at once and %d waiting, want %d and %d:\n%s", interrupted, waiting, tt.want, repositories-tt.want, logs.String())
			}
		})
	}
}

// The test binary has neither link-time values nor VCS settings.
func TestDescribeBuild(t *testing.T) {
	goVersion := runtime.Version()
	clone := &debug.BuildInfo{ // go build in a clone
		Main: debug.Module{Version: "v0.0.0-20261218101500-4a3638d6f1e2"},
		Settings: []debug.BuildSetting{
			{Key: "vcs", Value: "git"},
			{Key: "vcs.revision", Value: "4a3638d6f1e2c0b5e6a7d8f9a0b1c2d3e4f5a6b7"},
			{Key: "vcs.time", Value: "2026-12-18T10:15:00Z"},
		},
	}
	tests := []struct {
		name    string
		v, c, d string // as set at link time
		info    *debug.BuildInfo
		want    string
	}{
		{
			name: "link-time values win", v: "1.0.0", c: "0123456789abcdef0123456789abcdef01234567", d: "2026-12-20T09:00:00Z", info: clone,
			want: "go-git-em 1.0.0 (commit 0123456789abcdef0123456789abcdef01234567, built 2026-12-20T09:00:00Z, " + goVersion + ")",
		},
		{
			name: "go build in a clone", info: clone,
			want: "go-git-em v0.0.0-20261218101500-4a3638d6f1e2 (commit 4a3638d6f1e2c0b5e6a7d8f9a0b1c2d3e4f5a6b7, built 2026-12-18T10:15:00Z, " + goVersion + ")",
		},
		{name: "go install of a version", info: &debug.BuildInfo{Main: debug.Module{Version: "v1.0.0"}}, want: "go-git-em v1.0.0 (" + goVersion + ")"},
		{name: "no version", info: &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, want: "go-git-em dev (" + goVersion + ")"},
		{name: "no build info", want: "go-git-em dev (" + goVersion + ")"},
	}
	for _, tt := range tests {
		if got := describeBuild(tt.v, tt.c, tt.d, tt.info); got != tt.want {
			t.Errorf("%s: describeBuild = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// ~ expands to $HOME, or on Windows without it, to %USERPROFILE%.
func TestRunHome(t *testing.T) {
	home, profile := t.TempDir(), t.TempDir()
	args := []string{"validate", "--input", "https://example.com/a.git", "--output", "~/backups"}
	type homeTest struct {
		env  map[string]string
		want string // "" for none
	}
	tests := []homeTest{{map[string]string{"HOME": home, "USERPROFILE": profile}, home}}
	if runtime.GOOS == "windows" {
		tests = append(tests, homeTest{map[string]string{"USERPROFILE": profile}, profile})
	} else {
		tests = append(tests, homeTest{map[string]string{"USERPROFILE": profile}, ""})
	}
	for _, tt := range tests {
		code, stdout, stderr := runWith(t, args, tt.env)
		if tt.want == "" {
			if code != exitUsage || !strings.Contains(stderr, "HOME isn't set") {
				t.Errorf("with %v: exit code %d, stderr:\n%s\nwant HOME's absence reported", tt.env, code, stderr)
			}
			continue
		}
		if code != exitOK || !strings.Contains(stdout, "output: "+filepath.Join(tt.want, "backups")+"\n") {
			t.Errorf("with %v: exit code %d, stdout:\n%s\nstderr:\n%s", tt.env, code, stdout, stderr)
		}
	}
}

// runWith calls run with args and the given environment, and returns its exit
// code and output.
func runWith(t *testing.T, args []string, env map[string]string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	getenv := func(k string) string { return env[k] }
	code = run(t.Context(), args, getenv, &out, &errOut)
	return code, out.String(), errOut.String()
}

func checkOutput(t *testing.T, name, got, want string) {
	t.Helper()
	if want == "" && got != "" {
		t.Errorf("%s = %q, want it empty", name, got)
	}
	if !strings.Contains(got, want) {
		t.Errorf("%s = %q, want it to contain %q", name, got, want)
	}
}

func TestNewLogger(t *testing.T) {
	var buf bytes.Buffer
	logger := newLogger(&buf, slog.LevelWarn, "json", nil)
	logger.Info("hidden")
	logger.Warn("shown", "output", "/backups/x")

	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("want one JSON log line, got %q: %v", buf.String(), err)
	}
	if entry["level"] != "WARN" || entry["msg"] != "shown" || entry["output"] != "/backups/x" {
		t.Errorf("log entry = %v", entry)
	}
}

// Ctrl-C during startup isn't a missing git.
func TestRunInterruptedAtStart(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantLog  string
	}{
		{"backup", aRepo(t), exitFail, `level=ERROR msg=interrupted`},
		{"validate", append([]string{"validate"}, repoFlags(t)...), exitFail, `level=ERROR msg=interrupted`},
		{"check", append([]string{"check"}, repoFlags(t)...), exitFail, `level=ERROR msg=interrupted`},
		// Being stopped is how a daemon ends, even this early.
		{"cron", aDaemon(t), exitOK, `level=INFO msg=stopped`},
	}
	for _, tt := range tests {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var stdout, stderr bytes.Buffer
		code := run(ctx, tt.args, func(string) string { return "" }, &stdout, &stderr)
		if code != tt.wantCode || !strings.Contains(stderr.String(), tt.wantLog) || strings.Contains(stderr.String(), "needs git") {
			t.Errorf("%s: exit code %d, stderr:\n%s", tt.name, code, stderr.String())
		}
	}
}

// The cron command starts the daemon: it backs up at once, and returns exitOK
// when stopped.
func TestRunDaemonMode(t *testing.T) {
	code, stderr := runUntil(t, "msg=backup ", aDaemon(t))
	if code != exitOK {
		t.Errorf("exit code = %d, want %d", code, exitOK)
	}
	for _, want := range []string{`msg=scheduled `, ` schedule="0 0 * * *" next=`, `msg=backup `, ` result=failed `, "msg=stopping\n", "msg=stopped\n"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
}

// With --run-on-start=false, the daemon only waits for the schedules. Stopped
// as soon as it starts, it logs no backup, not even a skipped one at debug
// level.
func TestRunDaemonNoRunOnStart(t *testing.T) {
	code, stderr := runUntil(t, "msg=scheduled ", append(aDaemon(t), "--run-on-start=false", "--log-level", "debug"))
	if code != exitOK || strings.Contains(stderr, "msg=backup") || !strings.Contains(stderr, "msg=stopped\n") {
		t.Errorf("exit code %d, stderr:\n%s", code, stderr)
	}
}

// runUntil calls run, and stops it, as a signal would, once it logs a line
// that contains marker. Its deadline only bounds a failure.
func runUntil(t *testing.T, marker string, args []string) (code int, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var buf bytes.Buffer
	seen := false
	logs := writerFunc(func(p []byte) (int, error) {
		if bytes.Contains(p, []byte(marker)) {
			seen = true
			cancel()
		}
		return buf.Write(p)
	})
	code = run(ctx, args, func(string) string { return "" }, io.Discard, logs)
	if !seen {
		t.Errorf("run never logged %q, and its deadline stopped it:\n%s", marker, buf.String())
	}
	return code, buf.String()
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
