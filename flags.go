package apprun

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"slices"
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

type whenRequirement struct {
	value   string
	targets []string
}

type flagRuleConfig struct {
	required     bool
	requires     []string
	requiresWhen []whenRequirement
	conflicts    []string
	oneOf        []string
}

// FlagOption configures declarative validation rules and dependencies on a flag.
type FlagOption func(*flagRuleConfig)

// Required marks a flag as required (must be non-empty / explicitly set).
func Required() FlagOption {
	return func(r *flagRuleConfig) {
		r.required = true
	}
}

// Requires requires every named flag in others to be active whenever this flag is active.
func Requires(others ...string) FlagOption {
	return func(r *flagRuleConfig) {
		for _, o := range others {
			if name := normalizeFlagName(o); name != "" {
				r.requires = append(r.requires, name)
			}
		}
	}
}

// RequiresWhen requires every named flag in others to be active whenever this flag equals value.
func RequiresWhen(value string, others ...string) FlagOption {
	return func(r *flagRuleConfig) {
		var cleaned []string
		for _, o := range others {
			if name := normalizeFlagName(o); name != "" {
				cleaned = append(cleaned, name)
			}
		}
		if len(cleaned) > 0 {
			r.requiresWhen = append(r.requiresWhen, whenRequirement{value: value, targets: cleaned})
		}
	}
}

// ConflictsWith forbids any named flag in others from being active when this flag is active.
func ConflictsWith(others ...string) FlagOption {
	return func(r *flagRuleConfig) {
		for _, o := range others {
			if name := normalizeFlagName(o); name != "" {
				r.conflicts = append(r.conflicts, name)
			}
		}
	}
}

// OneOf restricts a non-empty flag value (or slice elements) to the allowed values.
func OneOf(allowed ...string) FlagOption {
	return func(r *flagRuleConfig) {
		r.oneOf = append(r.oneOf, allowed...)
	}
}

func normalizeFlagName(s string) string {
	return strings.TrimLeft(strings.TrimSpace(s), "-")
}

func buildFlagRules(opts []FlagOption) flagRuleConfig {
	var cfg flagRuleConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

type flagDef struct {
	Name       string
	Short      string
	Kind       FlagKind
	Default    any
	Usage      string
	Global     bool
	Persistent bool
	Rules      flagRuleConfig
	cliSet     bool
	resolved   any
}

type tokenStream struct {
	raw        []string
	consumed   []bool
	localOwner []*Cmd
	flagStart  int // index of first flag token, or len(raw) if absent
}

func isFlagToken(tok string) bool {
	return strings.HasPrefix(tok, "-") && tok != "-"
}

func newTokenStream(args []string) *tokenStream {
	flagStart := len(args)
	for i, a := range args {
		if isFlagToken(a) {
			flagStart = i
			break
		}
	}
	return &tokenStream{
		raw:        append([]string(nil), args...),
		consumed:   make([]bool, len(args)),
		localOwner: make([]*Cmd, len(args)),
		flagStart:  flagStart,
	}
}

func (ts *tokenStream) followingValueIndices(idx int) []int {
	var out []int
	for j := idx + 1; j < len(ts.raw); j++ {
		if isFlagToken(ts.raw[j]) {
			break
		}
		out = append(out, j)
	}
	return out
}

func (ts *tokenStream) consumeString(name, short string) (string, bool, error) {
	vals, ok, err := ts.consumeValues(nil, name, short, FlagString)
	if err != nil || !ok {
		return "", ok, err
	}
	return vals[len(vals)-1], true, nil
}

func (ts *tokenStream) consumeValues(owner *Cmd, name, short string, kind FlagKind) ([]string, bool, error) {
	var out []string
	var found bool
	isBool := kind == FlagBool
	isPlural := isPluralKind(kind)

	for i := ts.flagStart; i < len(ts.raw); i++ {
		if ts.consumed[i] || (owner != nil && ts.localOwner[i] == owner) {
			continue
		}
		tok := ts.raw[i]
		if !isFlagToken(tok) {
			continue
		}

		m := matchFlagToken(tok, name, short, isBool)
		if !m.matched {
			continue
		}

		if m.clusterBool {
			body := strings.TrimPrefix(tok, "-")
			remaining := strings.ReplaceAll(body, short, "")
			if remaining == "" {
				ts.markToken(i, owner)
				if next := ts.followingValueIndices(i); len(next) > 0 {
					return nil, false, fmt.Errorf("flag -%s does not take a value (got %q)", short, ts.raw[next[0]])
				}
			} else {
				ts.raw[i] = "-" + remaining
			}
			found = true
			out = append(out, "true")
			continue
		}

		vals, err := ts.collectFlagOccurrence(owner, i, m.label, isBool, isPlural, m.inlineVal, m.hasEq)
		if err != nil {
			return nil, false, err
		}
		found = true
		out = append(out, vals...)
	}

	return out, found, nil
}

type tokenMatch struct {
	label       string
	matched     bool
	clusterBool bool
	inlineVal   string
	hasEq       bool
}

func matchFlagToken(tok, name, short string, isBool bool) tokenMatch {
	if strings.HasPrefix(tok, "--") {
		flagName, val, eq := strings.Cut(tok[2:], "=")
		if flagName == name {
			return tokenMatch{label: "--" + name, matched: true, inlineVal: val, hasEq: eq}
		}
		return tokenMatch{}
	}
	if short == "" {
		return tokenMatch{}
	}
	flagShort, val, eq := strings.Cut(tok[1:], "=")
	if flagShort == short {
		return tokenMatch{label: "-" + short, matched: true, inlineVal: val, hasEq: eq}
	}
	if isBool && !eq && len(tok) > 2 && strings.Contains(tok[1:], short) {
		return tokenMatch{label: "-" + short, matched: true, clusterBool: true}
	}
	return tokenMatch{}
}

func (ts *tokenStream) collectFlagOccurrence(owner *Cmd, idx int, label string, isBool, isPlural bool, inlineVal string, hasEq bool) ([]string, error) {
	ts.markToken(idx, owner)
	following := ts.followingValueIndices(idx)

	if hasEq {
		if len(following) > 0 {
			return nil, fmt.Errorf("unexpected value %q after %s=%s", ts.raw[following[0]], label, inlineVal)
		}
		return []string{inlineVal}, nil
	}

	if isBool {
		if len(following) > 0 {
			return nil, fmt.Errorf("flag %s does not take a value (got %q)", label, ts.raw[following[0]])
		}
		return []string{"true"}, nil
	}

	if len(following) == 0 {
		if isPlural {
			return nil, fmt.Errorf("flag %s requires at least one value", label)
		}
		return nil, fmt.Errorf("flag %s requires a value", label)
	}

	if !isPlural && len(following) > 1 {
		vals := make([]string, len(following))
		for k, j := range following {
			vals[k] = ts.raw[j]
		}
		return nil, fmt.Errorf("flag %s accepts 1 value, got %d (%s)", label, len(vals), strings.Join(vals, " "))
	}

	out := make([]string, len(following))
	for k, j := range following {
		ts.markToken(j, owner)
		out[k] = ts.raw[j]
	}
	return out, nil
}

func isPluralKind(kind FlagKind) bool {
	return kind == FlagStrings || kind == FlagInts || kind == FlagDurations
}

func (ts *tokenStream) markToken(idx int, owner *Cmd) {
	if owner == nil {
		ts.consumed[idx] = true
		ts.localOwner[idx] = nil
		return
	}
	ts.localOwner[idx] = owner
}

func (ts *tokenStream) nextSubcommandIndex() int {
	for i := range ts.flagStart {
		if !ts.consumed[i] {
			return i
		}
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

func (ts *tokenStream) firstUnconsumedFlag(target *Cmd) (string, bool) {
	for i := ts.flagStart; i < len(ts.raw); i++ {
		if ts.consumed[i] {
			continue
		}
		if ts.localOwner[i] != nil {
			if ts.localOwner[i] != target {
				return ts.raw[i], true
			}
			continue
		}
		return ts.raw[i], true
	}
	return "", false
}

func (c *Cmd) registerGlobalFlags() error {
	globals := []flagDef{
		{Name: "version", Short: "V", Kind: FlagBool, Default: false, Usage: "print version and exit", Global: true},
	}
	if !c.state.app.noDefaultFlags {
		globals = append(globals,
			flagDef{Name: "config", Short: "c", Kind: FlagString, Default: "", Usage: "path to config file (json, yaml, toml, .env)", Global: true},
			flagDef{Name: "env", Short: "e", Kind: FlagString, Default: "dev", Usage: "target environment", Global: true},
			flagDef{Name: "update", Short: "u", Kind: FlagBool, Default: false, Usage: "apply changes (default is dry-run)", Global: true},
			flagDef{
				Name: "log-level", Kind: FlagString, Default: "info",
				Usage: "log level (debug, info, warn, error)", Global: true,
				Rules: buildFlagRules([]FlagOption{OneOf("debug", "info", "warn", "warning", "error")}),
			},
			flagDef{
				Name: "log-format", Kind: FlagString, Default: "text",
				Usage: "log format (text, json)", Global: true,
				Rules: buildFlagRules([]FlagOption{OneOf("text", "json")}),
			},
			flagDef{
				Name: "log-output", Kind: FlagString, Default: "stderr",
				Usage: "log output destination (stderr, stdout, syslog, or file path)", Global: true,
			},
			flagDef{Name: "verbose", Short: "v", Kind: FlagBool, Default: false, Usage: "enable debug logging", Global: true},
			flagDef{Name: "quiet", Short: "q", Kind: FlagBool, Default: false, Usage: "suppress non-error logs", Global: true},
			flagDef{
				Name: "summary-format", Kind: FlagString, Default: "text",
				Usage: "summary output format (text, json, none)", Global: true,
				Rules: buildFlagRules([]FlagOption{OneOf("text", "json", "none")}),
			},
			flagDef{Name: "summary-email-to", Kind: FlagStrings, Default: []string(nil), Usage: "email address(es) to send non-empty summary to", Global: true},
			flagDef{
				Name: "always-email-summary", Kind: FlagBool, Default: false,
				Usage: "email summary even when no work was done", Global: true,
				Rules: buildFlagRules([]FlagOption{Requires("summary-email-to")}),
			},
			flagDef{Name: "error-email-to", Kind: FlagStrings, Default: []string(nil), Usage: "email address(es) to send encountered errors to", Global: true},
			flagDef{Name: "warn-email-to", Kind: FlagStrings, Default: []string(nil), Usage: "email address(es) to send encountered warnings to", Global: true},
		)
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
	def.Name = normalizeFlagName(def.Name)
	def.Short = normalizeFlagName(def.Short)
	if def.Name == "" {
		c.recordErr(errors.New("flag name cannot be empty"))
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

	c.state.cfg.SetDefault(def.Name, def.Default)

	var owner *Cmd
	if !def.Global && !def.Persistent {
		owner = c
	}

	cliVals, hasCLI, err := c.state.tokens.consumeValues(owner, def.Name, def.Short, def.Kind)
	if err != nil {
		c.recordErr(err)
		return def.Default
	}

	def.cliSet = hasCLI
	if hasCLI {
		parsed, err := parseFlagValues(def.Kind, cliVals)
		if err != nil {
			c.recordErr(fmt.Errorf("flag --%s: %w", def.Name, err))
			return def.Default
		}
		def.resolved = parsed
		c.state.cfg.SetFlag(def.Name, parsed)
	} else {
		resolved, err := lookupTyped(c.state.cfg, def)
		if err != nil {
			c.recordErr(fmt.Errorf("config for --%s: %w", def.Name, err))
			return def.Default
		}
		def.resolved = resolved
	}

	if def.Global {
		c.state.globals = append(c.state.globals, def)
	} else {
		c.flags = append(c.flags, def)
	}
	return def.resolved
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
	for _, f := range c.flags {
		if f.Name == def.Name {
			return fmt.Errorf("duplicate flag --%s", def.Name)
		}
		if def.Short != "" && f.Short == def.Short {
			return fmt.Errorf("duplicate short flag -%s (already used by --%s)", def.Short, f.Name)
		}
	}
	for p := c.parent; p != nil; p = p.parent {
		for _, f := range p.flags {
			if !f.Persistent {
				continue
			}
			if f.Name == def.Name {
				return fmt.Errorf("flag --%s conflicts with inherited persistent flag", def.Name)
			}
			if def.Short != "" && f.Short == def.Short {
				return fmt.Errorf("short flag -%s conflicts with inherited persistent flag --%s", def.Short, f.Name)
			}
		}
	}
	return nil
}

func parseCSV[T any](vals []string, parse func(string) (T, error)) ([]T, error) {
	var out []T
	for _, v := range vals {
		for part := range strings.SplitSeq(v, ",") {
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

func (c *Cmd) visibleFlags() []flagDef {
	var all []flagDef
	all = append(all, c.state.globals...)
	for p := c.parent; p != nil; p = p.parent {
		for _, f := range p.flags {
			if f.Persistent {
				all = append(all, f)
			}
		}
	}
	all = append(all, c.flags...)
	return all
}

func isFlagActive(def flagDef) bool {
	if def.Kind == FlagBool {
		b, _ := def.resolved.(bool)
		return b
	}
	if def.Kind == FlagString || isPluralKind(def.Kind) {
		return !isZeroDefault(def.resolved)
	}
	return def.cliSet || !isZeroDefault(def.resolved)
}

func formatFlagValues(def flagDef) []string {
	switch v := def.resolved.(type) {
	case []string:
		return v
	case []int:
		out := make([]string, len(v))
		for i, n := range v {
			out[i] = strconv.Itoa(n)
		}
		return out
	case []time.Duration:
		out := make([]string, len(v))
		for i, d := range v {
			out[i] = d.String()
		}
		return out
	default:
		s := strings.TrimSpace(fmt.Sprint(v))
		if s == "" {
			return nil
		}
		return []string{s}
	}
}

func (c *Cmd) validateTokens() error {
	if tok, bad := c.state.tokens.firstUnconsumedFlag(c); bad {
		return fmt.Errorf("unknown flag: %s", tok)
	}
	return nil
}

func (c *Cmd) validateFlagRules() error {
	defs := c.visibleFlags()
	byName := make(map[string]flagDef, len(defs))
	for _, f := range defs {
		byName[f.Name] = f
	}

	for _, f := range defs {
		active := isFlagActive(f)
		if f.Rules.required && !active {
			return fmt.Errorf("missing required flag --%s", f.Name)
		}
		if len(f.Rules.oneOf) > 0 && !isZeroDefault(f.resolved) {
			for _, val := range formatFlagValues(f) {
				if !slices.Contains(f.Rules.oneOf, val) {
					return fmt.Errorf("invalid value %q for --%s (expected one of: %s)", val, f.Name, strings.Join(f.Rules.oneOf, ", "))
				}
			}
		}
		if active {
			for _, dep := range f.Rules.requires {
				if target, ok := byName[dep]; !ok || !isFlagActive(target) {
					return fmt.Errorf("flag --%s requires --%s", f.Name, dep)
				}
			}
			for _, conflict := range f.Rules.conflicts {
				if target, ok := byName[conflict]; ok && isFlagActive(target) {
					return fmt.Errorf("flag --%s cannot be used together with --%s", f.Name, conflict)
				}
			}
		}
		if err := checkRequiresWhen(f, byName); err != nil {
			return err
		}
	}
	return nil
}

func checkRequiresWhen(f flagDef, byName map[string]flagDef) error {
	if len(f.Rules.requiresWhen) == 0 {
		return nil
	}
	vals := formatFlagValues(f)
	for _, req := range f.Rules.requiresWhen {
		if !slices.Contains(vals, req.value) {
			continue
		}
		for _, dep := range req.targets {
			if target, ok := byName[dep]; !ok || !isFlagActive(target) {
				return fmt.Errorf("flag --%s=%s requires --%s", f.Name, req.value, dep)
			}
		}
	}
	return nil
}

func (c *Cmd) writeHelp(w io.Writer) error {
	if c.description != "" {
		fmt.Fprintf(w, "%s - %s\n\n", c.pathString(), c.description)
	} else {
		fmt.Fprintf(w, "%s\n\n", c.pathString())
	}

	usageLine := c.pathString() + " [command] [flags]"
	fmt.Fprintf(w, "Usage:\n  %s\n", usageLine)

	fmt.Fprintln(w, "\nCommands:")
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, sub := range c.subcommands {
		fmt.Fprintf(tw, "  %s\t%s\n", sub.name, sub.summary)
	}
	fmt.Fprintf(tw, "  %s\t%s\n", "help", "show help for this command")
	if c.parent == nil {
		fmt.Fprintf(tw, "  %s\t%s\n", "version", "print version and exit")
	}
	flushTabWriter(tw)

	if len(c.flags) > 0 {
		fmt.Fprintln(w, "\nFlags:")
		writeFlagSection(w, c.flags, c.state.cfg)
	}

	var inherited []flagDef
	for p := c.parent; p != nil; p = p.parent {
		for _, f := range p.flags {
			if f.Persistent {
				inherited = append(inherited, f)
			}
		}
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
		meta := formatFlagMeta(f, cfg, envPrefix)
		defStr := ""
		if !isZeroDefault(f.Default) {
			defStr = fmt.Sprintf(" (default %v)", f.Default)
		}
		fmt.Fprintf(tw, "  %s\t%s%s%s\n", names, f.Usage, defStr, meta)
	}
	flushTabWriter(tw)
}

func flushTabWriter(tw *tabwriter.Writer) {
	if err := tw.Flush(); err != nil {
		slog.Debug("flush usage output failed", "err", err)
	}
}

func formatFlagMeta(f flagDef, cfg *appconf.Config, envPrefix string) string {
	var parts []string
	if f.Rules.required {
		parts = append(parts, "required")
	}
	if len(f.Rules.requires) > 0 {
		parts = append(parts, "requires --"+strings.Join(f.Rules.requires, ", --"))
	}
	if len(f.Rules.conflicts) > 0 {
		parts = append(parts, "conflicts with --"+strings.Join(f.Rules.conflicts, ", --"))
	}
	if envPrefix != "" {
		parts = append(parts, "env: "+cfg.EnvVarName(f.Name))
	}
	if len(parts) == 0 {
		return ""
	}
	return " [" + strings.Join(parts, "; ") + "]"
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
