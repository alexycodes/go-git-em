package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/alexycodes/go-git-em/internal/backup"
	"github.com/alexycodes/go-git-em/internal/config"
	"github.com/alexycodes/go-git-em/internal/gitcmd"
)

// Exit codes. A daemon stopped by a signal exits exitOK. exitFail also covers
// backup, check or validate interrupted at startup, and runtime errors. A dry
// run of a backup exits as the backup does.
const (
	exitOK    = 0 // success
	exitFail  = 1 // a backup failed, a check found damage or couldn't check, or either was interrupted or found its output locked
	exitUsage = 2 // usage or configuration error, or git is missing or too old
)

var logLevels = map[string]slog.Level{
	"debug": slog.LevelDebug,
	"info":  slog.LevelInfo,
	"warn":  slog.LevelWarn,
	"error": slog.LevelError,
}

// byLevel orders the names in logLevels, the most detailed first.
func byLevel(a, b string) int { return cmp.Compare(logLevels[a], logLevels[b]) }

// envPrefix starts the environment variable of each flag (envName).
const envPrefix = "GGE_"

// A command is one of go-git-em's commands.
type command struct{ name, summary string }

// commands are go-git-em's commands, in the order usage lists them.
var commands = []command{
	{"backup", "back up every repository once, then exit"},
	{"cron", "back up each repository on its schedule, until stopped"},
	{"check", "check the snapshots and mirrors already backed up, then exit"},
	{"validate", "validate the config and git, print the repositories to back up, then exit"},
	{"version", "print the version"},
}

// run is the whole program. It takes its arguments, environment and output
// streams as parameters, so tests can call it directly.
func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	f, code := parseArgs(args, getenv, stderr)
	if f == nil {
		return code
	}
	if f.cmd.name == "version" {
		fmt.Fprintln(stdout, versionString())
		return exitOK
	}

	logger := newLogger(stderr, logLevels[f.logLevel.value], f.logFormat.value, nil)
	repos, file, code := loadConfig(ctx, logger, f, getenv)
	if code != exitOK {
		return code
	}
	logger = newLogger(stderr, logLevels[f.logLevel.value], f.logFormat.value, credentials(repos))
	if f.cmd.name == "validate" {
		warnNoSchedule(ctx, logger, repos, f.set[flagInput])
	}

	git := &gitcmd.Runner{}
	gitVersion, err := git.Version(ctx)
	if ctx.Err() != nil {
		if f.cmd.name == "cron" {
			return stopped(ctx, logger)
		}
		logger.ErrorContext(ctx, "interrupted")
		return exitFail
	}
	if !gitUsable(ctx, logger, gitVersion, err) {
		return exitUsage
	}
	if !backup.CanLock {
		logger.WarnContext(ctx, "this system can't lock outputs: two go-git-em processes could use one at once")
	}

	parallel := resolveParallel(f.parallel.value, file)
	job := func(repo config.Repository, log *slog.Logger) *backup.Job {
		return &backup.Job{Repo: repo, Git: git, Log: log}
	}
	runBackup := func(ctx context.Context, repo config.Repository, log *slog.Logger) (backup.Result, error) {
		return job(repo, log).Run(ctx)
	}
	switch f.cmd.name {
	case "validate":
		return printReport(ctx, logger, stdout, validateReport{Git: gitVersion, Config: filePath(file), Parallel: parallel, Repositories: repos})
	case "backup":
		if f.dryRun {
			return runDryRun(ctx, logger, repos, parallel, func(ctx context.Context, repo config.Repository, log *slog.Logger) (backup.DryRunResult, error) {
				return job(repo, log).DryRun(ctx)
			})
		}
		return runOnce(ctx, logger, repos, parallel, runBackup)
	case "check":
		return runCheck(ctx, logger, repos, parallel, func(ctx context.Context, repo config.Repository, log *slog.Logger) (backup.CheckResult, error) {
			return job(repo, log).Check(ctx, f.full)
		})
	case "cron":
		return runDaemon(ctx, logger, repos, parallel, f.runOnStart, runBackup)
	default:
		logger.ErrorContext(ctx, "this command isn't implemented", "command", f.cmd.name)
		return exitFail
	}
}

// parseArgs reads the command and its flags, those set by variables included.
// If there's nothing to run, it returns nil and the exit code, after printing
// the help or a usage error.
func parseArgs(args []string, getenv func(string) string, stderr io.Writer) (f *flags, code int) {
	if len(args) == 0 {
		usage(stderr)
		return nil, exitUsage
	}
	name, args := args[0], args[1:]
	switch name {
	case "-h", "-help", "--h", "--help":
		usage(stderr)
		return nil, exitOK
	case "-version", "--version":
		name = "version"
	}
	i := slices.IndexFunc(commands, func(c command) bool { return c.name == name })
	if i < 0 {
		if strings.HasPrefix(name, "-") {
			name, _, _ = strings.Cut(name, "=") // the value can be a secret
			fmt.Fprintf(stderr, "flags go after a command: %s\n", name)
		} else {
			fmt.Fprintf(stderr, "unknown command %q\n", redactArg(name))
		}
		usage(stderr)
		return nil, exitUsage
	}

	f = newFlags(commands[i], stderr)
	if err := f.fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil, exitOK
	} else if err != nil {
		return nil, exitUsage // the flag package has already printed the error and usage
	}
	if f.fs.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected argument %q\n", redactArg(f.fs.Arg(0)))
		f.fs.Usage()
		return nil, exitUsage
	}
	if err := errors.Join(setFromEnv(f.fs, getenv), setFromEnv(f.varsOnly, getenv)); err != nil {
		fmt.Fprintln(stderr, err)
		return nil, exitUsage
	}
	for _, fs := range []*flag.FlagSet{f.fs, f.varsOnly} {
		fs.Visit(func(fl *flag.Flag) { f.set[fl.Name] = true })
	}
	if err := checkFlagCombinations(f); err != nil {
		fmt.Fprintln(stderr, err)
		return nil, exitUsage
	}
	return f, exitOK
}

// redactArg hides all of a misplaced URL but its scheme: it can be an input
// with credentials or a ping URL, and nothing says which.
func redactArg(arg string) string {
	if scheme, _, ok := strings.Cut(arg, "://"); ok {
		return scheme + "://xxxxx"
	}
	return arg
}

// loadConfig returns the repositories that the flags and the config file give,
// and the file, or nil if there's none. If they're wrong, it logs why, and
// returns no repository and the exit code.
func loadConfig(ctx context.Context, logger *slog.Logger, f *flags, getenv func(string) string) (repos []config.Repository, file *config.File, code int) {
	wd, err := os.Getwd()
	if err != nil {
		logger.ErrorContext(ctx, "can't get the current directory", "err", err)
		return nil, nil, exitFail
	}
	home := getenv("HOME")
	if home == "" && runtime.GOOS == "windows" {
		home = getenv("USERPROFILE")
	}
	opts := config.Options{Cron: f.cmd.name == "cron", Offline: f.cmd.name == "check", WorkDir: wd, Home: home}
	if f.set[flagSSHKey] {
		opts.SSHKey, opts.SSHKeyLabel = f.sshKey, f.label(flagSSHKey)
	}
	if f.set[flagInput] {
		opts.Input = &config.Repo{Input: f.input, Output: f.output}
		if f.set[flagSchedule] {
			opts.Input.Schedule = f.schedule
		}
		if f.set[flagRetention] {
			opts.Input.Retention = &f.retention
		}
		opts.Input.Ping = f.ping
	}
	if path, byDefault := configPath(f); path != "" {
		if file, err = config.Load(path); err != nil {
			logConfigError(ctx, logger, err)
			return nil, nil, exitUsage
		}
		if byDefault {
			logger.InfoContext(ctx, "using the config file in the current directory", "config", file.Path)
		}
	}
	if repos, err = config.Resolve(file, opts); err != nil {
		logConfigError(ctx, logger, err)
		return nil, nil, exitUsage
	}
	return repos, file, exitOK
}

// warnNoSchedule warns about each repository that the cron command would
// refuse. The --input repository, if there's one, is the last.
func warnNoSchedule(ctx context.Context, logger *slog.Logger, repos []config.Repository, input bool) {
	for i, repo := range repos {
		switch {
		case repo.Schedule != "":
		case input && i == len(repos)-1:
			repoLogger(logger, repo).WarnContext(ctx, "no schedule: the cron command needs one, such as with --schedule")
		default:
			repoLogger(logger, repo).WarnContext(ctx, "no schedule: the cron command needs one")
		}
	}
}

// gitUsable reports whether git runs and is new enough, given what
// Runner.Version returned, and logs what it finds.
func gitUsable(ctx context.Context, logger *slog.Logger, version string, err error) bool {
	if err != nil {
		logger.ErrorContext(ctx, "go-git-em needs git on PATH", "err", err)
		return false
	}
	logger.InfoContext(ctx, "found git", "version", version)
	switch old, known := gitcmd.TooOld(version); {
	case old:
		logger.ErrorContext(ctx, "go-git-em needs a newer git", "version", version, "minimum", gitcmd.MinVersion)
		return false
	case !known:
		logger.WarnContext(ctx, "can't tell whether git is new enough", "version", version, "minimum", gitcmd.MinVersion)
	}
	return true
}

// The flags whose names the code also needs outside newFlags.
const (
	flagInput     = "input"
	flagOutput    = "output"
	flagSchedule  = "schedule"
	flagRetention = "retention"
	flagSSHKey    = "ssh-key"
	flagPing      = "ping"
	flagDryRun    = "dry-run"
)

// flags holds a command's flags. A command defines only the flags it takes:
// the others keep their defaults.
type flags struct {
	cmd                                     command
	fs                                      *flag.FlagSet
	varsOnly                                *flag.FlagSet   // set by their variables, but not on the command line
	set                                     map[string]bool // the names of those set on the command line or by their variable
	config, input, output, schedule, sshKey string
	ping                                    string
	retention                               int
	parallel                                minIntFlag // 0 if not set
	runOnStart, full, dryRun                bool
	logLevel, logFormat                     choiceFlag
}

// newFlags defines cmd's flags, which print their errors and usage to w.
func newFlags(cmd command, w io.Writer) *flags {
	f := &flags{
		cmd:        cmd,
		set:        make(map[string]bool),
		fs:         flag.NewFlagSet("go-git-em "+cmd.name, flag.ContinueOnError),
		varsOnly:   flag.NewFlagSet("", flag.ContinueOnError),
		parallel:   minIntFlag{min: 1},
		runOnStart: true,
		logLevel:   choiceFlag{value: "info", choices: slices.SortedFunc(maps.Keys(logLevels), byLevel)},
		logFormat:  choiceFlag{value: "text", choices: []string{"text", "json"}},
	}
	fs := f.fs
	fs.SetOutput(w)
	fs.Usage = func() { commandUsage(f) }
	if cmd.name == "version" {
		return f
	}
	fs.StringVar(&f.config, "config", "", "path to the YAML config file (default: "+config.DefaultFile+" in the current directory, if it's there and --input isn't given)")
	fs.StringVar(&f.input, flagInput, "", "add a repository: its URL or local path (needs --output)")
	fs.StringVar(&f.output, flagOutput, "", "output directory for the --input repository")
	// validate --schedule or --parallel would read as how to run the
	// validation. It reads their variables, to print what the others would use.
	settings := fs
	if cmd.name == "validate" {
		settings = f.varsOnly
	}
	if cmd.name == "cron" || cmd.name == "validate" { // backup and check ignore schedules
		settings.StringVar(&f.schedule, flagSchedule, "", "cron schedule for the --input repository (default: defaults.schedule)")
	}
	if cmd.name != "check" { // check neither prunes nor connects
		settings.IntVar(&f.retention, flagRetention, 0, "snapshots to keep for the --input repository, 0 for all (default: defaults.retention, else all)")
		settings.StringVar(&f.sshKey, flagSSHKey, "", "private key file for ssh inputs; replaces defaults.ssh_key")
		settings.StringVar(&f.ping, flagPing, "", "http or https URL to call after each successful backup of the --input repository")
	}
	parallelDefault := fmt.Sprintf(" (default: the config file's parallel, else %d)", config.DefaultParallel)
	if cmd.name == "check" {
		fs.Var(&f.parallel, "parallel", "maximum number of repositories checked at once"+parallelDefault)
		fs.BoolVar(&f.full, "full", false, "also restore every snapshot as a test: slower, and needs free space for a copy of one snapshot per repository checked at once")
	} else {
		settings.Var(&f.parallel, "parallel", "maximum number of backups running at once"+parallelDefault)
	}
	if cmd.name == "backup" {
		fs.BoolVar(&f.dryRun, flagDryRun, false, "contact each repository and say what a backup would do now, without backing up or deleting anything")
	}
	if cmd.name == "cron" {
		fs.BoolVar(&f.runOnStart, "run-on-start", true, "back up every repository at startup")
		// Read only to be refused if true (checkFlagCombinations).
		f.varsOnly.BoolVar(&f.dryRun, flagDryRun, false, "")
	}
	fs.Var(&f.logLevel, "log-level", "log level: "+f.logLevel.list())
	fs.Var(&f.logFormat, "log-format", "log format: "+f.logFormat.list())
	return f
}

// configPath returns the config file to read, or "": --config, else the
// default file in the current directory if it's there and --input isn't set,
// which byDefault reports. An empty --config counts as unset.
func configPath(f *flags) (path string, byDefault bool) {
	if f.config != "" || f.set[flagInput] {
		return f.config, false
	}
	// Lstat, so that a broken symlink is reported rather than taken for no file.
	if _, err := os.Lstat(config.DefaultFile); errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	return config.DefaultFile, true // config.Load reports any other error
}

// validateReport is what validate prints: the resolved configuration, as
// YAML, with credentials in URLs and the secret part of ping URLs hidden.
type validateReport struct {
	Git          string              `yaml:"git"`
	Config       string              `yaml:"config,omitempty"`
	Parallel     int                 `yaml:"parallel"`
	Repositories []config.Repository `yaml:"repositories"`
}

// printReport prints report to w, with credentials and ping URLs hidden.
func printReport(ctx context.Context, logger *slog.Logger, w io.Writer, report validateReport) int {
	report.Repositories = slices.Clone(report.Repositories)
	for i := range report.Repositories {
		report.Repositories[i].Input = config.Redact(report.Repositories[i].Input)
		report.Repositories[i].Ping = config.RedactPing(report.Repositories[i].Ping)
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := errors.Join(enc.Encode(report), enc.Close()); err != nil {
		logger.ErrorContext(ctx, "can't print the report", "err", err)
		return exitFail
	}
	if _, err := out.WriteTo(w); err != nil {
		logger.ErrorContext(ctx, "can't print the report", "err", err)
		return exitFail
	}
	return exitOK
}

// filePath returns the config file's path, or "" if there is none.
func filePath(file *config.File) string {
	if file == nil {
		return ""
	}
	return file.Path
}

// resolveParallel returns how many repositories to back up or check at once:
// flagValue (0 if not set), else the config file's, else the default.
func resolveParallel(flagValue int, file *config.File) int {
	switch {
	case flagValue > 0:
		return flagValue
	case file != nil && file.Parallel != nil:
		return *file.Parallel // config.Resolve has checked it
	}
	return config.DefaultParallel
}

// usage prints the commands.
func usage(w io.Writer) {
	fmt.Fprint(w, "Usage of go-git-em: <command> [flags]\n\nCommands:\n")
	for _, c := range commands {
		fmt.Fprintf(w, "  %-9s %s\n", c.name, c.summary)
	}
	fmt.Fprintln(w, "\nA command's flags come after it, and -h lists them.")
}

// flagLine matches the start of each flag in PrintDefaults' output.
var flagLine = regexp.MustCompile(`(?m)^  -`)

// commandUsage prints the flags of f's command, and how to set them with
// environment variables.
func commandUsage(f *flags) {
	fs := f.fs
	w := fs.Output()
	fmt.Fprintf(w, "Usage of go-git-em %s: %s.\n", f.cmd.name, f.cmd.summary)
	var defaults strings.Builder
	fs.SetOutput(&defaults)
	fs.PrintDefaults()
	fs.SetOutput(w)
	if defaults.Len() == 0 {
		return // no flags
	}
	// The docs write flags with two dashes, which the flag package also takes.
	fmt.Fprintf(w, "\n%s\nEach flag can also be set with an environment variable: %s, then the\n"+
		"flag's name in capitals with _ for -, such as %sLOG_LEVEL. A flag on the\n"+
		"command line wins over its variable.\n", flagLine.ReplaceAllString(defaults.String(), "  --"), envPrefix, envPrefix)
	if f.cmd.name == "validate" {
		var names []string
		f.varsOnly.VisitAll(func(fl *flag.Flag) { names = append(names, envName(fl.Name)) })
		fmt.Fprintf(w, "\nThese variables of the other commands' flags count too:\n%s.\n", strings.Join(names, ", "))
	}
}

// envName returns the environment variable of a flag: "log-level" → "GGE_LOG_LEVEL".
func envName(flagName string) string {
	return envPrefix + strings.ToUpper(strings.ReplaceAll(flagName, "-", "_"))
}

// label names a flag in messages: --ssh-key, or GGE_SSH_KEY for a command
// that reads only its variable.
func (f *flags) label(name string) string {
	if f.varsOnly.Lookup(name) != nil {
		return envName(name)
	}
	return "--" + name
}

// setFromEnv sets each flag not given on the command line from its environment
// variable, if that isn't empty, checked as on the command line. Variables of
// flags that fs doesn't define are ignored.
func setFromEnv(fs *flag.FlagSet, getenv func(string) string) error {
	onCommandLine := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { onCommandLine[f.Name] = true })
	var errs []error
	fs.VisitAll(func(f *flag.Flag) {
		if onCommandLine[f.Name] {
			return
		}
		name := envName(f.Name)
		value := getenv(name)
		if value == "" {
			return
		}
		if err := fs.Set(f.Name, value); err != nil {
			errs = append(errs, fmt.Errorf("invalid value %q for %s: %w", value, name, err))
		}
	})
	return errors.Join(errs...)
}

// checkFlagCombinations checks that --input and --output come together, that
// --schedule, --retention and --ping come with them, and that the cron command
// isn't asked for a dry run.
func checkFlagCombinations(f *flags) error {
	var errs []error
	// Ignoring the variable, as those of other flags a command doesn't take,
	// would back up and delete old snapshots although a dry run was asked for.
	if f.dryRun && f.varsOnly.Lookup(flagDryRun) != nil {
		errs = append(errs, fmt.Errorf("%s is set, but only the backup command has a dry run", f.label(flagDryRun)))
	}
	if f.set[flagInput] && !f.set[flagOutput] {
		errs = append(errs, errors.New("--input needs --output"))
	}
	for _, name := range []string{flagOutput, flagSchedule, flagRetention, flagPing} {
		if f.set[name] && !f.set[flagInput] {
			errs = append(errs, fmt.Errorf("%s needs --input: it applies only to the --input repository", f.label(name)))
		}
	}
	return errors.Join(errs...)
}

// logConfigError logs a configuration error, one entry per problem.
func logConfigError(ctx context.Context, logger *slog.Logger, err error) {
	var cfgErr *config.Error
	if !errors.As(err, &cfgErr) {
		logger.ErrorContext(ctx, "can't read the config file", "err", err)
		return
	}
	for _, problem := range cfgErr.Problems {
		logger.ErrorContext(ctx, "invalid config", "problem", problem)
	}
}

// newLogger returns a logger that writes to w in the given format, "text" or
// "json". If hide isn't nil, it rewrites every message, and every string or
// error value, with it: log anything that could hold an input as one of those.
func newLogger(w io.Writer, level slog.Level, format string, hide *strings.Replacer) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	if hide != nil {
		opts.ReplaceAttr = func(_ []string, a slog.Attr) slog.Attr {
			switch v := a.Value.Any().(type) {
			case string:
				a.Value = slog.StringValue(hide.Replace(v))
			case error:
				a.Value = slog.StringValue(hide.Replace(v.Error()))
			}
			return a
		}
	}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// credentials returns a replacer that hides the credentials of every input
// in log lines, or nil if no input has any. git's errors quote their
// arguments, and its stderr may quote an input too.
func credentials(repos []config.Repository) *strings.Replacer {
	var pairs []string
	for _, repo := range repos {
		pairs = append(pairs, config.CredentialReplacements(repo.Input)...)
	}
	if pairs == nil {
		return nil
	}
	return strings.NewReplacer(pairs...)
}

// versionString describes this build: its version, commit, build date and Go version.
func versionString() string {
	info, _ := debug.ReadBuildInfo()
	return describeBuild(version, commit, date, info)
}

// describeBuild is versionString, given the values set at link time and the
// build info, if any, which fills in those that aren't.
func describeBuild(v, c, d string, info *debug.BuildInfo) string {
	if info != nil {
		if v == "" && info.Main.Version != "(devel)" {
			v = info.Main.Version
		}
		for _, s := range info.Settings {
			switch {
			case s.Key == "vcs.revision" && c == "":
				c = s.Value
			case s.Key == "vcs.time" && d == "":
				d = s.Value
			}
		}
	}
	if v == "" {
		v = "dev"
	}

	var details []string
	if c != "" {
		details = append(details, "commit "+c)
	}
	if d != "" {
		details = append(details, "built "+d)
	}
	details = append(details, runtime.Version())
	return fmt.Sprintf("go-git-em %s (%s)", v, strings.Join(details, ", "))
}

// choiceFlag is a string flag that accepts only the listed values.
type choiceFlag struct {
	value   string
	choices []string
}

func (f *choiceFlag) String() string { return f.value }

func (f *choiceFlag) Set(s string) error {
	if !slices.Contains(f.choices, s) {
		return fmt.Errorf("must be one of %s", f.list())
	}
	f.value = s
	return nil
}

func (f *choiceFlag) list() string { return strings.Join(f.choices, ", ") }

// minIntFlag is an int flag with a minimum value.
type minIntFlag struct {
	value int
	min   int
}

func (f *minIntFlag) String() string { return strconv.Itoa(f.value) }

func (f *minIntFlag) Set(s string) error {
	v, err := strconv.Atoi(s)
	if err != nil {
		return errors.New("must be a whole number")
	}
	if v < f.min {
		return fmt.Errorf("must be at least %d", f.min)
	}
	f.value = v
	return nil
}
