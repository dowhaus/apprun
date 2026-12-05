package apprun

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/dowhaus/appconf"
)

type runState struct {
	app     *App
	cfg     *appconf.Config
	tokens  *tokenStream
	defers  *deferStack
	logger  *slog.Logger
	summary *Summary
	diag    *diagCollector
	globals []flagDef
}

type subcommand struct {
	name    string
	summary string
	fn      CommandFunc
}

// Cmd is passed to CommandFunc builders to register flags and subcommands,
// access configuration, register cleanup hooks, and obtain the root context
// and I/O streams.
type Cmd struct {
	name         string
	description  string
	ctx          context.Context //nolint:containedctx // exposes execution context through Cmd
	state        *runState
	parent       *Cmd
	flags        []flagDef
	subcommands  []subcommand
	regErrs      []error
	isHelpCmd    bool
	isVersionCmd bool
}

func newCmd(name, description string, ctx context.Context, state *runState, parent *Cmd) *Cmd {
	return &Cmd{
		name:        name,
		description: description,
		ctx:         ctx,
		state:       state,
		parent:      parent,
	}
}

// Context returns the root signal-aware context for this execution.
func (c *Cmd) Context() context.Context { return c.ctx }

// Config returns the underlying *appconf.Config shared by the application.
func (c *Cmd) Config() *appconf.Config { return c.state.cfg }

// Logger returns the structured slog.Logger configured to write to stderr.
func (c *Cmd) Logger() *slog.Logger { return c.state.logger }

// Stdin returns the configured standard input reader.
func (c *Cmd) Stdin() io.Reader { return c.state.app.stdin }

// Stdout returns the configured standard output writer (kept clean for pipeable output).
func (c *Cmd) Stdout() io.Writer { return c.state.app.stdout }

// Stderr returns the configured standard error writer.
func (c *Cmd) Stderr() io.Writer { return c.state.app.stderr }

// HasPipedStdin reports whether stdin is connected to a pipe or non-TTY reader.
func (c *Cmd) HasPipedStdin() bool {
	f, ok := c.state.app.stdin.(*os.File)
	if !ok {
		return c.state.app.stdin != nil
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) == 0
}

// ReadStdinBytes reads all bytes from stdin.
func (c *Cmd) ReadStdinBytes() ([]byte, error) {
	return io.ReadAll(c.state.app.stdin)
}

// ReadStdinLines reads stdin line-by-line without trailing newline characters.
func (c *Cmd) ReadStdinLines() ([]string, error) {
	scanner := bufio.NewScanner(c.state.app.stdin)
	var lines []string
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

// Defer registers a cleanup function to run in LIFO order before exit, even on
// error, signal interruption, or panic recovery.
func (c *Cmd) Defer(fn func()) {
	if fn == nil {
		return
	}
	c.state.defers.push(func() error {
		fn()
		return nil
	})
}

// DeferErr registers an error-returning cleanup function to run in LIFO order before exit.
func (c *Cmd) DeferErr(fn func() error) {
	if fn == nil {
		return
	}
	c.state.defers.push(fn)
}

// AddWarning records a warning encountered during execution for optional email delivery
// (and adds it to the active Summary if present).
func (c *Cmd) AddWarning(msg string) {
	if c.state.summary != nil {
		c.state.summary.AddWarning(msg)
		return
	}
	c.state.diag.addWarning(msg)
}

// AddWarningf formats and records a warning encountered during execution.
func (c *Cmd) AddWarningf(format string, args ...any) {
	c.AddWarning(fmt.Sprintf(format, args...))
}

// AddError records an error encountered during execution for optional email delivery
// (and adds it to the active Summary if present).
func (c *Cmd) AddError(err error) {
	if err == nil {
		return
	}
	if c.state.summary != nil {
		c.state.summary.AddError(err)
		return
	}
	c.state.diag.addError(err.Error())
}

// AddSummary initializes a thread-safe run Summary that flushes to stdout
// (and optional email via --summary-email-to) after all deferred cleanups
// complete on normal exit, error, signal, or panic.
func (c *Cmd) AddSummary(title string) *Summary {
	if c.state.summary != nil {
		return c.state.summary
	}
	s := newSummary(title, c.state.app, c.state.cfg, c.state.diag)
	c.state.summary = s
	return s
}

// Summary returns the active run Summary if AddSummary has been called, or nil.
func (c *Cmd) Summary() *Summary { return c.state.summary }

// AddSubCommand attaches a subcommand to c.
func (c *Cmd) AddSubCommand(name, summary string, fn CommandFunc) {
	name = strings.TrimSpace(name)
	if name == "" {
		c.recordErr(errors.New("subcommand name cannot be empty"))
		return
	}
	if fn == nil {
		c.recordErr(fmt.Errorf("subcommand %q cannot have nil builder", name))
		return
	}
	if name == "help" {
		c.recordErr(errors.New(`subcommand "help" is reserved on all commands`))
		return
	}
	if c.parent == nil && name == "version" {
		c.recordErr(errors.New(`subcommand "version" is reserved as a root command`))
		return
	}
	if _, exists := c.findSubcommand(name); exists {
		c.recordErr(fmt.Errorf("duplicate subcommand %q", name))
		return
	}
	c.subcommands = append(c.subcommands, subcommand{name: name, summary: summary, fn: fn})
}

func (c *Cmd) findSubcommand(name string) (subcommand, bool) {
	for _, s := range c.subcommands {
		if s.name == name {
			return s, true
		}
	}
	return subcommand{}, false
}

func registerTyped[T any](c *Cmd, name, short string, kind FlagKind, persistent bool, def T, usage string, opts []FlagOption) T {
	val, _ := c.registerFlag(flagDef{
		Name:       name,
		Short:      short,
		Kind:       kind,
		Default:    def,
		Usage:      usage,
		Persistent: persistent,
		Rules:      buildFlagRules(opts),
	}).(T)
	return val
}

// RegisterString registers a local string flag on c and returns its resolved value.
func (c *Cmd) RegisterString(name, short, def, usage string, opts ...FlagOption) string {
	return registerTyped(c, name, short, FlagString, false, def, usage, opts)
}

// RegisterBool registers a local bool flag on c and returns its resolved value.
func (c *Cmd) RegisterBool(name, short string, def bool, usage string, opts ...FlagOption) bool {
	return registerTyped(c, name, short, FlagBool, false, def, usage, opts)
}

// RegisterInt registers a local int flag on c and returns its resolved value.
func (c *Cmd) RegisterInt(name, short string, def int, usage string, opts ...FlagOption) int {
	return registerTyped(c, name, short, FlagInt, false, def, usage, opts)
}

// RegisterInt64 registers a local int64 flag on c and returns its resolved value.
func (c *Cmd) RegisterInt64(name, short string, def int64, usage string, opts ...FlagOption) int64 {
	return registerTyped(c, name, short, FlagInt64, false, def, usage, opts)
}

// RegisterFloat64 registers a local float64 flag on c and returns its resolved value.
func (c *Cmd) RegisterFloat64(name, short string, def float64, usage string, opts ...FlagOption) float64 {
	return registerTyped(c, name, short, FlagFloat64, false, def, usage, opts)
}

// RegisterDuration registers a local time.Duration flag on c and returns its resolved value.
func (c *Cmd) RegisterDuration(name, short string, def time.Duration, usage string, opts ...FlagOption) time.Duration {
	return registerTyped(c, name, short, FlagDuration, false, def, usage, opts)
}

// RegisterStrings registers a repeatable/multi-value local []string flag on c and returns its resolved value.
func (c *Cmd) RegisterStrings(name, short string, def []string, usage string, opts ...FlagOption) []string {
	return registerTyped(c, name, short, FlagStrings, false, def, usage, opts)
}

// RegisterInts registers a repeatable/multi-value local []int flag on c and returns its resolved value.
func (c *Cmd) RegisterInts(name, short string, def []int, usage string, opts ...FlagOption) []int {
	return registerTyped(c, name, short, FlagInts, false, def, usage, opts)
}

// RegisterDurations registers a repeatable/multi-value local []time.Duration flag on c and returns its resolved value.
func (c *Cmd) RegisterDurations(name, short string, def []time.Duration, usage string, opts ...FlagOption) []time.Duration {
	return registerTyped(c, name, short, FlagDurations, false, def, usage, opts)
}

// RegisterPersistentString registers a persistent string flag inherited by subcommands of c.
func (c *Cmd) RegisterPersistentString(name, short, def, usage string, opts ...FlagOption) string {
	return registerTyped(c, name, short, FlagString, true, def, usage, opts)
}

// RegisterPersistentBool registers a persistent bool flag inherited by subcommands of c.
func (c *Cmd) RegisterPersistentBool(name, short string, def bool, usage string, opts ...FlagOption) bool {
	return registerTyped(c, name, short, FlagBool, true, def, usage, opts)
}

// RegisterPersistentInt registers a persistent int flag inherited by subcommands of c.
func (c *Cmd) RegisterPersistentInt(name, short string, def int, usage string, opts ...FlagOption) int {
	return registerTyped(c, name, short, FlagInt, true, def, usage, opts)
}

// RegisterPersistentInt64 registers a persistent int64 flag inherited by subcommands of c.
func (c *Cmd) RegisterPersistentInt64(name, short string, def int64, usage string, opts ...FlagOption) int64 {
	return registerTyped(c, name, short, FlagInt64, true, def, usage, opts)
}

// RegisterPersistentFloat64 registers a persistent float64 flag inherited by subcommands of c.
func (c *Cmd) RegisterPersistentFloat64(name, short string, def float64, usage string, opts ...FlagOption) float64 {
	return registerTyped(c, name, short, FlagFloat64, true, def, usage, opts)
}

// RegisterPersistentDuration registers a persistent time.Duration flag inherited by subcommands of c.
func (c *Cmd) RegisterPersistentDuration(name, short string, def time.Duration, usage string, opts ...FlagOption) time.Duration {
	return registerTyped(c, name, short, FlagDuration, true, def, usage, opts)
}

// RegisterPersistentStrings registers a persistent []string flag inherited by subcommands of c.
func (c *Cmd) RegisterPersistentStrings(name, short string, def []string, usage string, opts ...FlagOption) []string {
	return registerTyped(c, name, short, FlagStrings, true, def, usage, opts)
}

// RegisterPersistentInts registers a persistent []int flag inherited by subcommands of c.
func (c *Cmd) RegisterPersistentInts(name, short string, def []int, usage string, opts ...FlagOption) []int {
	return registerTyped(c, name, short, FlagInts, true, def, usage, opts)
}

// RegisterPersistentDurations registers a persistent []time.Duration flag inherited by subcommands of c.
func (c *Cmd) RegisterPersistentDurations(name, short string, def []time.Duration, usage string, opts ...FlagOption) []time.Duration {
	return registerTyped(c, name, short, FlagDurations, true, def, usage, opts)
}

// GetString reads a resolved string flag or config value by name.
func (c *Cmd) GetString(name string) string { return c.state.cfg.GetString(name) }

// GetBool reads a resolved bool flag or config value by name.
func (c *Cmd) GetBool(name string) bool { return c.state.cfg.GetBool(name) }

// GetInt reads a resolved int flag or config value by name.
func (c *Cmd) GetInt(name string) int { return c.state.cfg.GetInt(name) }

// GetInt64 reads a resolved int64 flag or config value by name.
func (c *Cmd) GetInt64(name string) int64 { return c.state.cfg.GetInt64(name) }

// GetFloat64 reads a resolved float64 flag or config value by name.
func (c *Cmd) GetFloat64(name string) float64 { return c.state.cfg.GetFloat64(name) }

// GetDuration reads a resolved time.Duration flag or config value by name.
func (c *Cmd) GetDuration(name string) time.Duration { return c.state.cfg.GetDuration(name) }

// GetStrings reads a resolved []string flag or config value by name.
func (c *Cmd) GetStrings(name string) []string { return c.state.cfg.GetStrings(name) }

// GetInts reads a resolved []int flag or config value by name.
func (c *Cmd) GetInts(name string) []int { return c.state.cfg.GetInts(name) }

// GetDurations reads a resolved []time.Duration flag or config value by name.
func (c *Cmd) GetDurations(name string) []time.Duration { return c.state.cfg.GetDurations(name) }

func (c *Cmd) recordErr(err error) {
	if err != nil {
		c.regErrs = append(c.regErrs, err)
	}
}

func (c *Cmd) pathString() string {
	var parts []string
	for cur := c; cur != nil; cur = cur.parent {
		parts = append(parts, cur.name)
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, " ")
}
