package apprun

import (
	"bufio"
	"context"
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
	ctx          context.Context
	state        *runState
	parent       *Cmd
	flags        []flagDef
	subcommands  []subcommand
	regErrs      []error
	minArgs      int
	maxArgs      int // -1 means unlimited
	argBoundsSet bool
	helpTarget   *Cmd
	isVersionCmd bool
}

func newCmd(name, description string, ctx context.Context, state *runState, parent *Cmd) *Cmd {
	return &Cmd{
		name:        name,
		description: description,
		ctx:         ctx,
		state:       state,
		parent:      parent,
		maxArgs:     -1,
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

// AddSummary initializes a thread-safe run Summary and schedules a deferred flush
// to stdout (or email when --summary-to is set) on normal exit, error, signal, or panic.
func (c *Cmd) AddSummary(title string) *Summary {
	if c.state.summary != nil {
		return c.state.summary
	}
	s := newSummary(title, c.state.app, c.state.cfg)
	c.state.summary = s
	c.state.defers.push(func() error {
		return s.flush()
	})
	return s
}

// Summary returns the active run Summary if AddSummary has been called, or nil.
func (c *Cmd) Summary() *Summary { return c.state.summary }

// RegisterCommand attaches a subcommand to c.
func (c *Cmd) RegisterCommand(name, summary string, fn CommandFunc) {
	name = strings.TrimSpace(name)
	if name == "" {
		c.recordErr(fmt.Errorf("subcommand name cannot be empty"))
		return
	}
	if fn == nil {
		c.recordErr(fmt.Errorf("subcommand %q cannot have nil builder", name))
		return
	}
	if c.parent == nil && (name == "help" || name == "version") {
		c.recordErr(fmt.Errorf("subcommand %q is reserved as a global subcommand", name))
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

// NoArgs rejects any positional arguments passed to this command.
func (c *Cmd) NoArgs() {
	c.argBoundsSet = true
	c.minArgs = 0
	c.maxArgs = 0
}

// ExactArgs requires exactly n positional arguments.
func (c *Cmd) ExactArgs(n int) {
	if n < 0 {
		n = 0
	}
	c.argBoundsSet = true
	c.minArgs = n
	c.maxArgs = n
}

// MinArgs requires at least n positional arguments.
func (c *Cmd) MinArgs(n int) {
	if n < 0 {
		n = 0
	}
	c.argBoundsSet = true
	c.minArgs = n
	c.maxArgs = -1
}

// MaxArgs allows at most n positional arguments.
func (c *Cmd) MaxArgs(n int) {
	if n < 0 {
		n = 0
	}
	c.argBoundsSet = true
	c.minArgs = 0
	c.maxArgs = n
}

// Args returns all remaining non-flag positional arguments.
func (c *Cmd) Args() []string {
	return c.state.tokens.remainingPositionals()
}

// Arg returns the i-th positional argument, or "" if out of bounds.
func (c *Cmd) Arg(i int) string {
	args := c.Args()
	if i < 0 || i >= len(args) {
		return ""
	}
	return args[i]
}

func registerTyped[T any](c *Cmd, name, short string, kind FlagKind, def T, usage string) T {
	return c.registerFlag(flagDef{Name: name, Short: short, Kind: kind, Default: def, Usage: usage}).(T)
}

// RegisterString registers a string flag and returns its resolved value.
func (c *Cmd) RegisterString(name, short, def, usage string) string {
	return registerTyped(c, name, short, FlagString, def, usage)
}

// RegisterBool registers a bool flag and returns its resolved value.
func (c *Cmd) RegisterBool(name, short string, def bool, usage string) bool {
	return registerTyped(c, name, short, FlagBool, def, usage)
}

// RegisterInt registers an int flag and returns its resolved value.
func (c *Cmd) RegisterInt(name, short string, def int, usage string) int {
	return registerTyped(c, name, short, FlagInt, def, usage)
}

// RegisterInt64 registers an int64 flag and returns its resolved value.
func (c *Cmd) RegisterInt64(name, short string, def int64, usage string) int64 {
	return registerTyped(c, name, short, FlagInt64, def, usage)
}

// RegisterFloat64 registers a float64 flag and returns its resolved value.
func (c *Cmd) RegisterFloat64(name, short string, def float64, usage string) float64 {
	return registerTyped(c, name, short, FlagFloat64, def, usage)
}

// RegisterDuration registers a time.Duration flag and returns its resolved value.
func (c *Cmd) RegisterDuration(name, short string, def time.Duration, usage string) time.Duration {
	return registerTyped(c, name, short, FlagDuration, def, usage)
}

// RegisterStrings registers a repeatable/comma-separated []string flag and returns its resolved value.
func (c *Cmd) RegisterStrings(name, short string, def []string, usage string) []string {
	return registerTyped(c, name, short, FlagStrings, def, usage)
}

// RegisterInts registers a repeatable/comma-separated []int flag and returns its resolved value.
func (c *Cmd) RegisterInts(name, short string, def []int, usage string) []int {
	return registerTyped(c, name, short, FlagInts, def, usage)
}

// RegisterDurations registers a repeatable/comma-separated []time.Duration flag and returns its resolved value.
func (c *Cmd) RegisterDurations(name, short string, def []time.Duration, usage string) []time.Duration {
	return registerTyped(c, name, short, FlagDurations, def, usage)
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
