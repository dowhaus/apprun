package apprun

import (
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dowhaus/appconf"
)

// FlagKind identifies the value type of a registered flag.
type FlagKind int

const (
	FlagString FlagKind = iota
	FlagBool
	FlagInt
	FlagInt64
	FlagFloat64
	FlagDuration
	FlagStrings
	FlagInts
	FlagDurations
)

type flagDef struct {
	Name    string
	Short   string
	Kind    FlagKind
	Default any
	Usage   string
	Global  bool
}

type tokenStream struct {
	raw      []string
	consumed []bool
	ddIndex  int // index of "--", or len(raw) if absent
}

func newTokenStream(args []string) *tokenStream {
	dd := len(args)
	for i, a := range args {
		if a == "--" {
			dd = i
			break
		}
	}
	consumed := make([]bool, len(args))
	if dd < len(args) {
		consumed[dd] = true // "--" itself is a separator, not a positional arg
	}
	return &tokenStream{
		raw:      append([]string(nil), args...),
		consumed: consumed,
		ddIndex:  dd,
	}
}

func (ts *tokenStream) consumeString(name, short string) (string, bool, error) {
	vals, ok, err := ts.consumeValues(name, short, false)
	if err != nil || !ok {
		return "", ok, err
	}
	return vals[len(vals)-1], true, nil
}

func (ts *tokenStream) consumeValues(name, short string, isBool bool) ([]string, bool, error) {
	var out []string
	var found bool

	for i := 0; i < ts.ddIndex; i++ {
		if ts.consumed[i] {
			continue
		}
		tok := ts.raw[i]
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue
		}

		if strings.HasPrefix(tok, "--") {
			body := tok[2:]
			flagName, inlineVal, hasEq := strings.Cut(body, "=")
			if flagName != name {
				continue
			}
			ts.consumed[i] = true
			found = true
			if isBool {
				if hasEq {
					out = append(out, inlineVal)
				} else {
					out = append(out, "true")
				}
				continue
			}
			if hasEq {
				out = append(out, inlineVal)
				continue
			}
			val, err := ts.consumeNextValue(i, "--"+name)
			if err != nil {
				return nil, false, err
			}
			out = append(out, val)
			continue
		}

		// Short flag handling: -x, -x=val, -x val, or combined bool cluster -vh.
		if short == "" {
			continue
		}
		body := tok[1:]
		flagShort, inlineVal, hasEq := strings.Cut(body, "=")
		if flagShort == short {
			ts.consumed[i] = true
			found = true
			if isBool {
				if hasEq {
					out = append(out, inlineVal)
				} else {
					out = append(out, "true")
				}
				continue
			}
			if hasEq {
				out = append(out, inlineVal)
				continue
			}
			val, err := ts.consumeNextValue(i, "-"+short)
			if err != nil {
				return nil, false, err
			}
			out = append(out, val)
			continue
		}

		// Support removing a short bool flag from a cluster like -vh or -vv.
		if isBool && !hasEq && len(body) > 1 && strings.Contains(body, short) {
			remaining := strings.ReplaceAll(body, short, "")
			if remaining == "" {
				ts.consumed[i] = true
			} else {
				ts.raw[i] = "-" + remaining
			}
			found = true
			out = append(out, "true")
		}
	}

	return out, found, nil
}

func (ts *tokenStream) consumeNextValue(idx int, flagLabel string) (string, error) {
	next := idx + 1
	if next >= ts.ddIndex || ts.consumed[next] {
		return "", fmt.Errorf("flag %s requires a value", flagLabel)
	}
	ts.consumed[next] = true
	return ts.raw[next], nil
}

func (ts *tokenStream) nextSubcommandIndex() int {
	for i := 0; i < ts.ddIndex; i++ {
		if ts.consumed[i] {
			continue
		}
		tok := ts.raw[i]
		if strings.HasPrefix(tok, "-") && tok != "-" {
			continue
		}
		return i
	}
	return -1
}

func (ts *tokenStream) peekSubcommand() (string, bool) {
	idx := ts.nextSubcommandIndex()
	if idx < 0 {
		return "", false
	}
	return ts.raw[idx], true
}

func (ts *tokenStream) consumeSubcommand() {
	if idx := ts.nextSubcommandIndex(); idx >= 0 {
		ts.consumed[idx] = true
	}
}

func (ts *tokenStream) firstUnconsumedFlag() (string, bool) {
	for i := 0; i < ts.ddIndex; i++ {
		if ts.consumed[i] {
			continue
		}
		tok := ts.raw[i]
		if strings.HasPrefix(tok, "-") && tok != "-" {
			return tok, true
		}
	}
	return "", false
}

func (ts *tokenStream) remainingPositionals() []string {
	var out []string
	for i := 0; i < len(ts.raw); i++ {
		if ts.consumed[i] {
			continue
		}
		if i < ts.ddIndex && strings.HasPrefix(ts.raw[i], "-") && ts.raw[i] != "-" {
			continue
		}
		out = append(out, ts.raw[i])
	}
	return out
}

func (c *Cmd) registerGlobalFlags() error {
	globals := []flagDef{
		{Name: "help", Short: "h", Kind: FlagBool, Default: false, Usage: "show help", Global: true},
		{Name: "version", Short: "V", Kind: FlagBool, Default: false, Usage: "print version and exit", Global: true},
		{Name: "config", Short: "c", Kind: FlagString, Default: "", Usage: "path to config file (json, yaml, toml, .env)", Global: true},
		{Name: "log-level", Short: "", Kind: FlagString, Default: "info", Usage: "log level (debug, info, warn, error)", Global: true},
		{Name: "log-format", Short: "", Kind: FlagString, Default: "text", Usage: "log format (text, json)", Global: true},
		{Name: "verbose", Short: "v", Kind: FlagBool, Default: false, Usage: "enable debug logging", Global: true},
		{Name: "quiet", Short: "q", Kind: FlagBool, Default: false, Usage: "suppress non-error logs", Global: true},
		{Name: "summary-format", Short: "", Kind: FlagString, Default: "text", Usage: "summary output format (text, json, none)", Global: true},
		{Name: "summary-to", Short: "", Kind: FlagString, Default: "stdout", Usage: "summary destination (stdout, email, both)", Global: true},
		{Name: "summary-email", Short: "", Kind: FlagString, Default: "", Usage: "override recipient address when emailing summary", Global: true},
	}
	globals = append(globals, c.state.app.extraGlobals...)
	for _, def := range globals {
		c.registerFlag(def)
		if len(c.regErrs) > 0 {
			return c.regErrs[0]
		}
	}
	return nil
}

func (c *Cmd) registerFlag(def flagDef) any {
	def.Name = strings.TrimLeft(strings.TrimSpace(def.Name), "-")
	def.Short = strings.TrimLeft(strings.TrimSpace(def.Short), "-")
	if def.Name == "" {
		c.recordErr(fmt.Errorf("flag name cannot be empty"))
		return def.Default
	}
	if len(def.Short) > 1 {
		c.recordErr(fmt.Errorf("short flag %q for --%s must be a single character", def.Short, def.Name))
		return def.Default
	}

	if err := c.checkFlagCollision(def); err != nil {
		c.recordErr(err)
		return def.Default
	}

	if def.Global {
		c.state.globals = append(c.state.globals, def)
	} else {
		c.flags = append(c.flags, def)
	}

	c.state.cfg.SetDefault(def.Name, def.Default)

	isBool := def.Kind == FlagBool
	cliVals, hasCLI, err := c.state.tokens.consumeValues(def.Name, def.Short, isBool)
	if err != nil {
		c.recordErr(err)
		return def.Default
	}

	if hasCLI {
		parsed, err := parseFlagValues(def.Kind, cliVals)
		if err != nil {
			c.recordErr(fmt.Errorf("flag --%s: %w", def.Name, err))
			return def.Default
		}
		c.state.cfg.SetFlag(def.Name, parsed)
		return parsed
	}

	resolved, err := lookupTyped(c.state.cfg, def)
	if err != nil {
		c.recordErr(fmt.Errorf("config for --%s: %w", def.Name, err))
		return def.Default
	}
	return resolved
}

func (c *Cmd) checkFlagCollision(def flagDef) error {
	for _, g := range c.state.globals {
		if g.Name == def.Name {
			return fmt.Errorf("flag --%s conflicts with reserved global flag", def.Name)
		}
		if def.Short != "" && g.Short == def.Short {
			return fmt.Errorf("short flag -%s conflicts with global flag --%s", def.Short, g.Name)
		}
	}
	for cur := c; cur != nil; cur = cur.parent {
		for _, f := range cur.flags {
			if f.Name == def.Name {
				return fmt.Errorf("duplicate flag --%s", def.Name)
			}
			if def.Short != "" && f.Short == def.Short {
				return fmt.Errorf("duplicate short flag -%s (already used by --%s)", def.Short, f.Name)
			}
		}
	}
	return nil
}

func parseCSV[T any](vals []string, parse func(string) (T, error)) ([]T, error) {
	var out []T
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			parsed, err := parse(part)
			if err != nil {
				return nil, err
			}
			out = append(out, parsed)
		}
	}
	return out, nil
}

func parseFlagValues(kind FlagKind, vals []string) (any, error) {
	last := vals[len(vals)-1]
	switch kind {
	case FlagString:
		return last, nil
	case FlagBool:
		return strconv.ParseBool(strings.TrimSpace(last))
	case FlagInt:
		n, err := strconv.ParseInt(strings.TrimSpace(last), 0, 0)
		return int(n), err
	case FlagInt64:
		return strconv.ParseInt(strings.TrimSpace(last), 0, 64)
	case FlagFloat64:
		return strconv.ParseFloat(strings.TrimSpace(last), 64)
	case FlagDuration:
		return time.ParseDuration(strings.TrimSpace(last))
	case FlagStrings:
		return parseCSV(vals, func(s string) (string, error) { return s, nil })
	case FlagInts:
		return parseCSV(vals, func(s string) (int, error) {
			n, err := strconv.ParseInt(s, 0, 0)
			return int(n), err
		})
	default: // FlagDurations
		return parseCSV(vals, time.ParseDuration)
	}
}

func lookupOrDefault[T any](fn func(string) (T, bool, error), name string, def any) (any, error) {
	v, ok, err := fn(name)
	if !ok {
		return def, err
	}
	return v, err
}

func lookupTyped(cfg *appconf.Config, def flagDef) (any, error) {
	switch def.Kind {
	case FlagString:
		return lookupOrDefault(cfg.LookupString, def.Name, def.Default)
	case FlagBool:
		return lookupOrDefault(cfg.LookupBool, def.Name, def.Default)
	case FlagInt:
		return lookupOrDefault(cfg.LookupInt, def.Name, def.Default)
	case FlagInt64:
		return lookupOrDefault(cfg.LookupInt64, def.Name, def.Default)
	case FlagFloat64:
		return lookupOrDefault(cfg.LookupFloat64, def.Name, def.Default)
	case FlagDuration:
		return lookupOrDefault(cfg.LookupDuration, def.Name, def.Default)
	case FlagStrings:
		return lookupOrDefault(cfg.LookupStrings, def.Name, def.Default)
	case FlagInts:
		return lookupOrDefault(cfg.LookupInts, def.Name, def.Default)
	default: // FlagDurations
		return lookupOrDefault(cfg.LookupDurations, def.Name, def.Default)
	}
}

func (c *Cmd) validateArgs() error {
	if tok, bad := c.state.tokens.firstUnconsumedFlag(); bad {
		return fmt.Errorf("unknown flag: %s", tok)
	}
	if !c.argBoundsSet {
		return nil
	}
	n := len(c.Args())
	if n < c.minArgs {
		return fmt.Errorf("expected at least %d argument(s), got %d", c.minArgs, n)
	}
	if c.maxArgs >= 0 && n > c.maxArgs {
		return fmt.Errorf("expected at most %d argument(s), got %d", c.maxArgs, n)
	}
	return nil
}

func (c *Cmd) writeHelp(w io.Writer) error {
	if c.description != "" {
		fmt.Fprintf(w, "%s - %s\n\n", c.pathString(), c.description)
	} else {
		fmt.Fprintf(w, "%s\n\n", c.pathString())
	}

	usageLine := c.pathString() + " [flags]"
	if len(c.subcommands) > 0 {
		usageLine += " [command]"
	}
	fmt.Fprintf(w, "Usage:\n  %s\n", usageLine)

	if len(c.subcommands) > 0 {
		fmt.Fprintln(w, "\nCommands:")
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		for _, sub := range c.subcommands {
			fmt.Fprintf(tw, "  %s\t%s\n", sub.name, sub.summary)
		}
		if c.parent == nil {
			fmt.Fprintf(tw, "  %s\t%s\n", "help", "show help for a command")
			fmt.Fprintf(tw, "  %s\t%s\n", "version", "print version and exit")
		}
		_ = tw.Flush()
	}

	if len(c.flags) > 0 {
		fmt.Fprintln(w, "\nFlags:")
		writeFlagSection(w, c.flags, c.state.cfg)
	}

	var inherited []flagDef
	for p := c.parent; p != nil; p = p.parent {
		inherited = append(inherited, p.flags...)
	}
	if len(inherited) > 0 {
		fmt.Fprintln(w, "\nInherited Flags:")
		writeFlagSection(w, inherited, c.state.cfg)
	}

	fmt.Fprintln(w, "\nGlobal Flags:")
	writeFlagSection(w, c.state.globals, c.state.cfg)
	return nil
}

func writeFlagSection(w io.Writer, defs []flagDef, cfg *appconf.Config) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	envPrefix := cfg.EnvPrefix()
	for _, f := range defs {
		names := "--" + f.Name
		if f.Short != "" {
			names = "-" + f.Short + ", " + names
		}
		meta := ""
		if envPrefix != "" {
			meta = fmt.Sprintf(" [env: %s]", cfg.EnvVarName(f.Name))
		}
		defStr := ""
		if !isZeroDefault(f.Default) {
			defStr = fmt.Sprintf(" (default %v)", f.Default)
		}
		fmt.Fprintf(tw, "  %s\t%s%s%s\n", names, f.Usage, defStr, meta)
	}
	_ = tw.Flush()
}

func isZeroDefault(v any) bool {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Map:
		return rv.Len() == 0
	default:
		return rv.IsZero()
	}
}
