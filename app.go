// Package apprun provides an application runner for CLIs, scripts, and
// long-running servers with flag registration, layered appconf integration,
// root context propagation, signal handling, LIFO defer cleanup, panic
// recovery, structured stderr logging, and run summaries.
package apprun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dowhaus/appconf"
)

// Version is reported by --version and the built-in version subcommand.
// Release builds can override it at link time with:
//
//	-ldflags "-X github.com/dowhaus/apprun.Version=vX.Y.Z"
var Version = "dev"

// Mode identifies the entrypoint style used to construct an App.
type Mode int

const (
	ModeCLI Mode = iota
	ModeScript
	ModeServer
)

// CommandFunc configures flags and subcommands on c and returns the closure to
// execute after argument validation completes.
type CommandFunc func(c *Cmd) func() error

// Option configures an App instance.
type Option func(*App)

// WithVersion sets the application version reported by --version and `version`.
func WithVersion(v string) Option {
	return func(a *App) { a.version = v }
}

// WithDescription sets the top-level description printed in help output.
func WithDescription(desc string) Option {
	return func(a *App) { a.description = desc }
}

// WithEnvPrefix overrides the environment variable prefix (defaults to uppercased app name).
func WithEnvPrefix(prefix string) Option {
	return func(a *App) { a.envPrefix = prefix }
}

// WithConfig injects an existing *appconf.Config instead of creating a new one.
func WithConfig(cfg *appconf.Config) Option {
	return func(a *App) { a.cfg = cfg }
}

// WithAutoDotEnv enables loading a .env file in the current directory if present.
func WithAutoDotEnv(enabled bool) Option {
	return func(a *App) { a.autoDotEnv = enabled }
}

// WithIO overrides stdin, stdout, and stderr.
func WithIO(stdin io.Reader, stdout, stderr io.Writer) Option {
	return func(a *App) {
		if stdin != nil {
			a.stdin = stdin
		}
		if stdout != nil {
			a.stdout = stdout
		}
		if stderr != nil {
			a.stderr = stderr
		}
	}
}

// WithArgs overrides the CLI arguments used by Run and RunMain (defaults to os.Args[1:]).
func WithArgs(args ...string) Option {
	return func(a *App) {
		a.hasArgs = true
		a.args = append([]string(nil), args...)
	}
}

// WithExit overrides the process exit function used by RunMain (defaults to os.Exit).
func WithExit(fn func(int)) Option {
	return func(a *App) {
		if fn != nil {
			a.exit = fn
		}
	}
}

// WithShutdownTimeout sets the grace period for ModeServer goroutine shutdown on signal.
func WithShutdownTimeout(d time.Duration) Option {
	return func(a *App) {
		if d > 0 {
			a.shutdownTimeout = d
		}
	}
}

// WithSignals overrides the OS signals that cancel the root context.
func WithSignals(sigs ...os.Signal) Option {
	return func(a *App) {
		a.signals = append([]os.Signal(nil), sigs...)
	}
}

// WithNoDefaultFlags disables apprun's built-in default global flags
// (--config, --env, --update, --log-level, --log-format, --verbose, --quiet,
// --summary-format, --summary-email-to, --always-email-summary,
// --error-email-to, --warn-email-to), keeping only --version/-V along with
// any explicit WithGlobal* flags.
func WithNoDefaultFlags() Option {
	return func(a *App) { a.noDefaultFlags = true }
}

// WithSummaryMailer attaches a SummaryMailer used when --summary-email-to,
// --error-email-to, or --warn-email-to is configured.
func WithSummaryMailer(m SummaryMailer) Option {
	return func(a *App) { a.mailer = m }
}

// WithSyslogOpener overrides the syslog writer factory used by --log-output syslog.
func WithSyslogOpener(fn func(tag string) (io.WriteCloser, error)) Option {
	return func(a *App) { a.syslogOpener = fn }
}

// WithHostname overrides the hostname lookup used in summary email subjects and bodies.
func WithHostname(fn func() (string, error)) Option {
	return func(a *App) { a.hostname = fn }
}

func withGlobalTyped(name, short string, kind FlagKind, def any, usage string, opts []FlagOption) Option {
	return func(a *App) {
		a.extraGlobals = append(a.extraGlobals, flagDef{
			Name: name, Short: short, Kind: kind, Default: def, Usage: usage, Global: true, Rules: buildFlagRules(opts),
		})
	}
}

// WithGlobalString registers an additional global string flag available via c.GetString.
func WithGlobalString(name, short, def, usage string, opts ...FlagOption) Option {
	return withGlobalTyped(name, short, FlagString, def, usage, opts)
}

// WithGlobalBool registers an additional global bool flag available via c.GetBool.
func WithGlobalBool(name, short string, def bool, usage string, opts ...FlagOption) Option {
	return withGlobalTyped(name, short, FlagBool, def, usage, opts)
}

// WithGlobalInt registers an additional global int flag available via c.GetInt.
func WithGlobalInt(name, short string, def int, usage string, opts ...FlagOption) Option {
	return withGlobalTyped(name, short, FlagInt, def, usage, opts)
}

// WithGlobalDuration registers an additional global duration flag available via c.GetDuration.
func WithGlobalDuration(name, short string, def time.Duration, usage string, opts ...FlagOption) Option {
	return withGlobalTyped(name, short, FlagDuration, def, usage, opts)
}

// WithGlobalStrings registers an additional global []string flag available via c.GetStrings.
func WithGlobalStrings(name, short string, def []string, usage string, opts ...FlagOption) Option {
	return withGlobalTyped(name, short, FlagStrings, def, usage, opts)
}

type exitError struct {
	code int
	err  error
}

// NewExitError wraps err with an explicit process exit code.
func NewExitError(code int, err error) error {
	return &exitError{code: code, err: err}
}

func (e *exitError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("exit status %d", e.code)
	}
	return e.err.Error()
}

func (e *exitError) Unwrap() error { return e.err }

// ExitCode extracts the exit code for err (0 for nil, 1 for generic errors).
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	if ee, ok := errors.AsType[*exitError](err); ok {
		return ee.code
	}
	return 1
}

// App is the top-level application runner created by NewCLI, NewScript, or NewServer.
type App struct {
	name            string
	mode            Mode
	version         string
	description     string
	envPrefix       string
	cfg             *appconf.Config
	autoDotEnv      bool
	noDefaultFlags  bool
	stdin           io.Reader
	stdout          io.Writer
	stderr          io.Writer
	args            []string
	hasArgs         bool
	exit            func(int)
	shutdownTimeout time.Duration
	signals         []os.Signal
	mailer          SummaryMailer
	syslogOpener    func(string) (io.WriteCloser, error)
	hostname        func() (string, error)
	extraGlobals    []flagDef
	subcommands     []subcommand
	rootFn          CommandFunc
}

func newApp(rootFn CommandFunc, name, description string, mode Mode, opts ...Option) *App {
	if name == "" && len(os.Args) > 0 {
		name = filepath.Base(os.Args[0])
	}
	v := Version
	if v == "" {
		v = "dev"
	}
	a := &App{
		name:            name,
		mode:            mode,
		version:         v,
		description:     description,
		envPrefix:       name,
		stdin:           os.Stdin,
		stdout:          os.Stdout,
		stderr:          os.Stderr,
		exit:            os.Exit,
		shutdownTimeout: 10 * time.Second,
		signals:         []os.Signal{os.Interrupt, syscall.SIGTERM},
		rootFn:          rootFn,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	return a
}

// NewCLI creates an App configured for multi-subcommand CLI tools.
func NewCLI(rootFn CommandFunc, name, description string, opts ...Option) *App {
	return newApp(rootFn, name, description, ModeCLI, opts...)
}

// NewScript creates an App configured for single-purpose or hand-run scripts.
func NewScript(rootFn CommandFunc, name, description string, opts ...Option) *App {
	return newApp(rootFn, name, description, ModeScript, opts...)
}

// NewServer creates an App configured for long-running servers with managed
// goroutine shutdown on SIGINT/SIGTERM.
func NewServer(rootFn CommandFunc, name, description string, opts ...Option) *App {
	return newApp(rootFn, name, description, ModeServer, opts...)
}

// AddSubCommand registers a top-level subcommand on the root command.
func (a *App) AddSubCommand(name, summary string, fn CommandFunc) *App {
	a.subcommands = append(a.subcommands, subcommand{name: name, summary: summary, fn: fn})
	return a
}

// Run executes the application using configured args or os.Args[1:], prints any
// error to stderr, and exits the process with ExitCode(err) on failure.
func (a *App) Run() {
	if err := a.RunErr(); err != nil {
		fmt.Fprintf(a.stderr, "%s: %v\n", a.name, err)
		a.exit(ExitCode(err))
	}
}

// RunErr executes the application using configured args or os.Args[1:] and
// returns any error without exiting the process.
func (a *App) RunErr() error {
	var args []string
	if a.hasArgs {
		args = a.args
	} else if len(os.Args) > 1 {
		args = os.Args[1:]
	}
	return a.RunArgs(context.Background(), args)
}

// RunArgs executes the application with an explicit parent context and argument slice.
func (a *App) RunArgs(parentCtx context.Context, args []string) error {
	return a.run(parentCtx, args)
}

type deferEntry struct {
	fn func() error
}

type deferStack struct {
	mu      sync.Mutex
	entries []deferEntry
}

func (d *deferStack) push(fn func() error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries = append(d.entries, deferEntry{fn: fn})
}

func (d *deferStack) runAll(logger *slog.Logger) error {
	d.mu.Lock()
	entries := append([]deferEntry(nil), d.entries...)
	d.entries = nil
	d.mu.Unlock()

	var firstErr error
	for _, entry := range slices.Backward(entries) {
		func(entry deferEntry) {
			defer func() {
				if r := recover(); r != nil {
					err := fmt.Errorf("panic in defer: %v", r)
					if logger != nil {
						logger.Error("panic in deferred cleanup", "panic", r, "stack", string(debug.Stack()))
					}
					if firstErr == nil {
						firstErr = err
					}
				}
			}()
			if err := entry.fn(); err != nil && firstErr == nil {
				firstErr = err
			}
		}(entry)
	}
	return firstErr
}

//nolint:contextcheck // run converts optional nil parentCtx to Background for signal setup
func (a *App) run(parentCtx context.Context, rawArgs []string) (retErr error) {
	if a.rootFn == nil {
		return errors.New("apprun: no root command registered")
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}

	var sigCtx context.Context
	var stopSignals context.CancelFunc
	if len(a.signals) > 0 {
		sigCtx, stopSignals = signal.NotifyContext(parentCtx, a.signals...)
	} else {
		sigCtx, stopSignals = context.WithCancel(parentCtx)
	}
	defer stopSignals()

	cfg := a.cfg
	if cfg == nil {
		cfg = appconf.New(appconf.WithEnvPrefix(a.envPrefix))
	}
	if a.autoDotEnv {
		if err := cfg.LoadDotEnvIfExists(".env"); err != nil {
			return err
		}
	}
	cfg.LoadEnv()

	tokens := newTokenStream(rawArgs)

	// Pre-consume global --config / -c (when default globals are enabled) so config
	// files are loaded into appconf before RootCmd registers flags and resolves values.
	if !a.noDefaultFlags {
		cfgPath := cfg.GetString("config")
		if v, ok, err := tokens.consumeString("config", "c"); err != nil {
			return err
		} else if ok {
			cfgPath = v
		}
		if cfgPath != "" {
			if err := cfg.LoadFile(cfgPath); err != nil {
				return fmt.Errorf("load config %q: %w", cfgPath, err)
			}
			cfg.SetFlag("config", cfgPath)
		}
	}

	defers := &deferStack{}
	diag := newDiagCollector()
	state := &runState{
		app:    a,
		cfg:    cfg,
		tokens: tokens,
		defers: defers,
		diag:   diag,
	}

	root := newCmd(a.name, a.description, sigCtx, state, nil)
	if err := root.registerGlobalFlags(); err != nil {
		return err
	}
	logger, logCloser, err := a.buildLogger(cfg, diag)
	if err != nil {
		return err
	}
	if logCloser != nil {
		defer func() {
			if cerr := logCloser.Close(); cerr != nil {
				state.logger.Debug("close log writer failed", "err", cerr)
			}
		}()
	}
	state.logger = logger
	prevLogger := slog.Default()
	slog.SetDefault(state.logger)

	var serverPanicked bool
	var executionStarted bool

	// Ensure defers, default logger restoration, notifications, and panic recovery run once setup begins.
	defer func() {
		defer slog.SetDefault(prevLogger)
		r := recover()
		panicked := r != nil
		switch {
		case panicked:
			stack := string(debug.Stack())
			state.logger.Error("unhandled panic", "panic", r, "stack", stack)
			panicErr := NewExitError(2, fmt.Errorf("panic: %v", r))
			if state.summary != nil {
				state.summary.setOutcome("panicked", panicErr)
			}
			retErr = panicErr
		case serverPanicked:
			if state.summary != nil {
				state.summary.setOutcome("panicked", retErr)
			}
		case state.summary != nil && !executionStarted:
			// CLI usage, help, version, and pre-run validation errors skip run summaries and emails.
			state.summary.disable()
		case state.summary != nil:
			switch {
			case sigCtx.Err() != nil && retErr == nil:
				state.summary.setOutcome("interrupted", sigCtx.Err())
			case retErr != nil:
				if errors.Is(sigCtx.Err(), context.Canceled) {
					state.summary.setOutcome("interrupted", retErr)
				} else {
					state.summary.setOutcome("failed", retErr)
				}
			default:
				state.summary.setOutcome("ok", nil)
			}
		}

		if deferErr := defers.runAll(state.logger); deferErr != nil && retErr == nil {
			retErr = deferErr
		}
		if state.summary != nil {
			if sumErr := state.summary.flush(); sumErr != nil && retErr == nil {
				retErr = sumErr
			}
		}
		if retErr != nil {
			state.diag.addUniqueError(retErr)
		}
		if executionStarted || panicked {
			if mailErr := flushDiagEmails(a, cfg, state.diag); mailErr != nil && retErr == nil {
				retErr = mailErr
			}
		}
	}()

	target, closure, err := a.resolveCommand(root, a.rootFn)
	if err != nil {
		return err
	}

	if err := target.validateTokens(); err != nil {
		return err
	}

	// Built-in help and version requests skip rule validation and email notifications.
	if target.isHelpCmd {
		return target.writeHelp(a.stdout)
	}

	if cfg.GetBool("version") || target.isVersionCmd {
		_, err := fmt.Fprintf(a.stdout, "%s %s\n", a.name, a.version)
		return err
	}

	if err := target.validateFlagRules(); err != nil {
		return err
	}
	if err := a.validateMailer(cfg); err != nil {
		return err
	}

	if closure == nil && len(target.subcommands) > 0 {
		return target.writeHelp(a.stdout)
	}

	executionStarted = true
	if closure == nil {
		return nil
	}
	if a.mode == ModeServer {
		var err error
		err, serverPanicked = a.runServerClosure(sigCtx, state.logger, closure)
		return err
	}
	return closure()
}

func (a *App) validateMailer(cfg *appconf.Config) error {
	if a.noDefaultFlags || a.mailer != nil {
		return nil
	}
	for _, flagName := range []string{"summary-email-to", "error-email-to", "warn-email-to"} {
		if len(cfg.GetStrings(flagName)) > 0 {
			return fmt.Errorf("email notifications requested via --%s, but no SummaryMailer configured", flagName)
		}
	}
	return nil
}

func (a *App) runServerClosure(ctx context.Context, logger *slog.Logger, closure func() error) (error, bool) {
	type result struct {
		err      error
		panicked bool
	}
	resCh := make(chan result, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("unhandled panic", "panic", r, "stack", string(debug.Stack()))
				resCh <- result{
					err:      NewExitError(2, fmt.Errorf("panic: %v", r)),
					panicked: true,
				}
			}
		}()
		resCh <- result{err: closure()}
	}()

	select {
	case res := <-resCh:
		return res.err, res.panicked
	case <-ctx.Done():
		timer := time.NewTimer(a.shutdownTimeout)
		defer timer.Stop()
		select {
		case res := <-resCh:
			return res.err, res.panicked
		case <-timer.C:
			return fmt.Errorf("server shutdown timed out after %s: %w", a.shutdownTimeout, ctx.Err()), false
		}
	}
}

func (a *App) resolveCommand(root *Cmd, rootFn CommandFunc) (*Cmd, func() error, error) {
	closure := rootFn(root)
	for _, s := range a.subcommands {
		root.AddSubCommand(s.name, s.summary, s.fn)
	}
	if len(root.regErrs) > 0 {
		return root, nil, root.regErrs[0]
	}

	cur := root
	curClosure := closure

	for {
		firstPos, ok := cur.state.tokens.peekSubcommand()
		if !ok {
			break
		}

		// Built-in help subcommand available on every command level.
		if firstPos == "help" {
			cur.state.tokens.consumeSubcommand()
			if extra, hasExtra := cur.state.tokens.peekSubcommand(); hasExtra {
				if cur == root {
					if _, isSub := root.findSubcommand(extra); isSub {
						return cur, nil, fmt.Errorf("unexpected argument %q after \"help\" (use %q)", extra, cur.pathString()+" "+extra+" help")
					}
				}
				return cur, nil, fmt.Errorf("unexpected argument %q after \"help\"", extra)
			}
			cur.isHelpCmd = true
			return cur, nil, nil
		}
		if cur == root && firstPos == "version" {
			cur.state.tokens.consumeSubcommand()
			if extra, hasExtra := cur.state.tokens.peekSubcommand(); hasExtra {
				return cur, nil, fmt.Errorf("unexpected argument %q after \"version\"", extra)
			}
			cur.isVersionCmd = true
			return cur, nil, nil
		}

		sub, exists := cur.findSubcommand(firstPos)
		if !exists {
			return cur, nil, fmt.Errorf("unknown command %q for %q", firstPos, cur.pathString())
		}
		cur.state.tokens.consumeSubcommand()
		child := newCmd(sub.name, sub.summary, cur.ctx, cur.state, cur)
		curClosure = sub.fn(child)
		if len(child.regErrs) > 0 {
			return child, nil, child.regErrs[0]
		}
		cur = child
	}

	return cur, curClosure, nil
}

func (a *App) buildLogWriter(cfg *appconf.Config) (io.Writer, io.Closer, error) {
	dest := strings.TrimSpace(cfg.GetString("log-output"))
	switch strings.ToLower(dest) {
	case "", "stderr":
		return a.stderr, nil, nil
	case "stdout":
		return a.stdout, nil, nil
	case "syslog":
		opener := a.syslogOpener
		if opener == nil {
			opener = openSyslog
		}
		w, err := opener(a.name)
		if err != nil {
			return nil, nil, fmt.Errorf("open syslog: %w", err)
		}
		return w, w, nil
	default:
		path := strings.TrimPrefix(dest, "file:")
		//nolint:gosec // log-output path is explicitly configured by the operator
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return nil, nil, fmt.Errorf("open log file %s: %w", path, err)
		}
		return f, f, nil
	}
}

func (a *App) buildLogger(cfg *appconf.Config, diag *diagCollector) (*slog.Logger, io.Closer, error) {
	w, closer, err := a.buildLogWriter(cfg)
	if err != nil {
		return nil, nil, err
	}
	level := slog.LevelInfo
	switch strings.ToLower(cfg.GetString("log-level")) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	if cfg.GetBool("verbose") {
		level = slog.LevelDebug
	}
	if cfg.GetBool("quiet") {
		level = slog.LevelError
	}

	opts := &slog.HandlerOptions{Level: level}
	var base slog.Handler
	if strings.EqualFold(cfg.GetString("log-format"), "json") {
		base = slog.NewJSONHandler(w, opts)
	} else {
		base = slog.NewTextHandler(w, opts)
	}
	return slog.New(&capturingHandler{base: base, diag: diag}), closer, nil
}

var executablePath = os.Executable

// FindConfig returns the first regular file matching filename across the
// running binary's directory, ., any caller-supplied extra dirs, /opt/<appName>,
// /srv/<appName>, /etc/<appName>, and /etc/<appName>/secrets.
func FindConfig(appName, filename string, dirs ...string) string {
	candidates := make([]string, 0, len(dirs)+6)
	addDir := func(d string) {
		if d == "" || slices.Contains(candidates, d) {
			return
		}
		candidates = append(candidates, d)
	}
	if exe, err := executablePath(); err == nil && exe != "" {
		addDir(filepath.Dir(exe))
	}
	addDir(".")
	for _, d := range dirs {
		addDir(d)
	}
	if appName != "" {
		addDir(filepath.Join("/opt", appName))
		addDir(filepath.Join("/srv", appName))
		addDir(filepath.Join("/etc", appName))
		addDir(filepath.Join("/etc", appName, "secrets"))
	}
	for _, dir := range candidates {
		p := filepath.Join(dir, filename)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}
