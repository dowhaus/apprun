package apprun

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/smtp"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dowhaus/appconf"
)

// SummaryMailer delivers rendered run summaries, errors, or warnings over email or custom transports.
type SummaryMailer interface {
	SendSummary(subject, body, toOverride string) error
}

// SMTPOption configures an SMTP SummaryMailer created via NewSMTPMailer.
type SMTPOption func(*smtpMailer)

// WithSMTPPort sets the SMTP server port (defaults to 587).
func WithSMTPPort(port int) SMTPOption {
	return func(m *smtpMailer) {
		if port > 0 {
			m.port = port
		}
	}
}

// WithSMTPAuth sets SMTP PLAIN authentication credentials.
func WithSMTPAuth(username, password string) SMTPOption {
	return func(m *smtpMailer) {
		m.username = username
		m.password = password
	}
}

// WithSMTPTLS enables implicit TLS dialing instead of STARTTLS/plain SMTP.
func WithSMTPTLS(enabled bool) SMTPOption {
	return func(m *smtpMailer) {
		m.useTLS = enabled
	}
}

// WithSMTPDialer overrides how network connections to the SMTP server are established.
func WithSMTPDialer(fn func(network, addr string) (net.Conn, error)) SMTPOption {
	return func(m *smtpMailer) {
		m.dial = fn
	}
}

type smtpMailer struct {
	host     string
	port     int
	username string
	password string
	from     string
	to       []string
	useTLS   bool
	dial     func(network, addr string) (net.Conn, error)
}

// NewSMTPMailer constructs a SummaryMailer backed by net/smtp.
func NewSMTPMailer(host, from string, to []string, opts ...SMTPOption) SummaryMailer {
	m := &smtpMailer{
		host: host,
		port: 587,
		from: from,
		to:   append([]string(nil), to...),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// NewSMTPMailerFromConfig constructs an SMTP SummaryMailer configured from
// <APPNAME>_SMTP_* environment variables layered over smtp_config.json (located
// via FindConfig). Returns nil when smtp_host or smtp_from is unset.
func NewSMTPMailerFromConfig(appName string, dirs ...string) SummaryMailer {
	return newSMTPMailerFromConfig(appName, nil, dirs...)
}

func newSMTPMailerFromConfig(appName string, envLookup func(string) (string, bool), dirs ...string) SummaryMailer {
	opts := []appconf.Option{appconf.WithEnvPrefix(strings.ToUpper(appName))}
	if envLookup != nil {
		opts = append(opts, appconf.WithEnvLookup(envLookup))
	}
	cfg := appconf.New(opts...)
	cfg.LoadEnv()
	if path := FindConfig(appName, "smtp_config.json", dirs...); path != "" {
		if err := cfg.LoadFile(path); err != nil {
			slog.Warn("failed to load smtp config", "path", path, "error", err)
		}
	}
	host := strings.TrimSpace(cfg.GetString("smtp_host"))
	from := strings.TrimSpace(cfg.GetString("smtp_from"))
	if host == "" || from == "" {
		return nil
	}
	var smtpOpts []SMTPOption
	if port := cfg.GetInt("smtp_port"); port > 0 {
		smtpOpts = append(smtpOpts, WithSMTPPort(port))
	}
	if user := cfg.GetString("smtp_user"); user != "" {
		smtpOpts = append(smtpOpts, WithSMTPAuth(user, cfg.GetString("smtp_password")))
	}
	if _, ok := cfg.Get("smtp_tls"); ok {
		smtpOpts = append(smtpOpts, WithSMTPTLS(cfg.GetBool("smtp_tls")))
	}
	return NewSMTPMailer(host, from, cfg.GetStrings("smtp_to"), smtpOpts...)
}

var headerSanitizer = strings.NewReplacer("\r", "", "\n", "")

// SendSummary formats an RFC 5322 message and sends it via SMTP.
func (m *smtpMailer) SendSummary(subject, body, toOverride string) error {
	to := m.to
	if toOverride != "" {
		var parsed []string
		for part := range strings.SplitSeq(toOverride, ",") {
			part = headerSanitizer.Replace(strings.TrimSpace(part))
			if part != "" {
				parsed = append(parsed, part)
			}
		}
		to = parsed
	}
	if m.host == "" || m.from == "" || len(to) == 0 {
		return errors.New("apprun: incomplete SMTP config (need host, from, and to)")
	}
	addr := net.JoinHostPort(m.host, strconv.Itoa(m.port))

	var msg bytes.Buffer
	fmt.Fprintf(&msg, "From: %s\r\n", headerSanitizer.Replace(m.from))
	fmt.Fprintf(&msg, "To: %s\r\n", headerSanitizer.Replace(strings.Join(to, ", ")))
	fmt.Fprintf(&msg, "Subject: %s\r\n", headerSanitizer.Replace(subject))
	fmt.Fprintf(&msg, "MIME-Version: 1.0\r\n")
	fmt.Fprintf(&msg, "Content-Type: text/plain; charset=UTF-8\r\n\r\n")
	msg.WriteString(body)

	var auth smtp.Auth
	if m.username != "" {
		auth = smtp.PlainAuth("", m.username, m.password, m.host)
	}

	if m.dial != nil || m.useTLS {
		var conn net.Conn
		var err error
		if m.dial != nil {
			conn, err = m.dial("tcp", addr)
		} else {
			dialer := tls.Dialer{Config: &tls.Config{ServerName: m.host, MinVersion: tls.VersionTLS12}}
			conn, err = dialer.DialContext(context.Background(), "tcp", addr)
		}
		if err != nil {
			return err
		}
		client, err := smtp.NewClient(conn, m.host)
		if err != nil {
			return errors.Join(err, conn.Close())
		}
		defer client.Close()
		if auth != nil {
			if err := client.Auth(auth); err != nil {
				return err
			}
		}
		if err := client.Mail(m.from); err != nil {
			return err
		}
		for _, rcpt := range to {
			if err := client.Rcpt(rcpt); err != nil {
				return err
			}
		}
		wc, err := client.Data()
		if err != nil {
			return err
		}
		if _, err := wc.Write(msg.Bytes()); err != nil {
			return errors.Join(err, wc.Close())
		}
		if err := wc.Close(); err != nil {
			return err
		}
		return client.Quit()
	}

	return smtp.SendMail(addr, auth, m.from, to, msg.Bytes())
}

type diagCollector struct {
	mu       sync.Mutex
	warnings []string
	errors   []string
}

func newDiagCollector() *diagCollector {
	return &diagCollector{}
}

func (d *diagCollector) addWarning(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.warnings = append(d.warnings, msg)
}

func (d *diagCollector) addError(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.errors = append(d.errors, msg)
}

func (d *diagCollector) addUniqueError(err error) {
	msg := strings.TrimSpace(err.Error())
	if msg == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !slices.Contains(d.errors, msg) {
		d.errors = append(d.errors, msg)
	}
}

func (d *diagCollector) snapshot() ([]string, []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.warnings...), append([]string(nil), d.errors...)
}

type capturingHandler struct {
	base slog.Handler
	diag *diagCollector
}

func (h *capturingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= slog.LevelWarn || h.base.Enabled(ctx, level)
}

func (h *capturingHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		h.diag.addError(formatSlogRecord(r))
	} else if r.Level >= slog.LevelWarn {
		h.diag.addWarning(formatSlogRecord(r))
	}
	if h.base.Enabled(ctx, r.Level) {
		return h.base.Handle(ctx, r)
	}
	return nil
}

func (h *capturingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &capturingHandler{base: h.base.WithAttrs(attrs), diag: h.diag}
}

func (h *capturingHandler) WithGroup(name string) slog.Handler {
	return &capturingHandler{base: h.base.WithGroup(name), diag: h.diag}
}

func formatSlogRecord(r slog.Record) string {
	if r.NumAttrs() == 0 {
		return r.Message
	}
	var b strings.Builder
	b.WriteString(r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&b, " %s=%v", a.Key, a.Value)
		return true
	})
	return b.String()
}

// Summary collects thread-safe counters, fields, notes, warnings, and errors
// during a run and prints/emails them via a global Defer even on crash, panic,
// or SIGINT.
type Summary struct {
	mu          sync.Mutex
	app         *App
	cfg         *appconf.Config
	diag        *diagCollector
	title       string
	started     time.Time
	status      string
	errMsg      string
	disabled    bool
	shouldEmail func(SummarySnapshot) bool
	counters    map[string]int64
	fields      map[string]any
	lines       []string
	warnings    []string
	errors      []string
}

func newSummary(title string, app *App, cfg *appconf.Config, diag *diagCollector) *Summary {
	return &Summary{
		app:      app,
		cfg:      cfg,
		diag:     diag,
		title:    title,
		started:  time.Now().UTC(),
		status:   "running",
		counters: make(map[string]int64),
		fields:   make(map[string]any),
	}
}

func (s *Summary) disable() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.disabled = true
}

func (s *Summary) setOutcome(status string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
	if err != nil {
		s.errMsg = err.Error()
	}
}

// SetShouldEmail overrides the default non-zero heuristic deciding whether
// --summary-email-to sends an email (--always-email-summary still forces sending).
func (s *Summary) SetShouldEmail(fn func(SummarySnapshot) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shouldEmail = fn
}

// Inc increments a named counter by 1.
func (s *Summary) Inc(name string) {
	s.AddCounter(name, 1)
}

// AddCounter adds delta to a named counter.
func (s *Summary) AddCounter(name string, delta int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counters[name] += delta
}

// SetCounter sets a named counter to an exact value.
func (s *Summary) SetCounter(name string, val int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counters[name] = val
}

// SetField records a structured key-value field in the summary.
func (s *Summary) SetField(key string, val any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fields[key] = val
}

// AddLine appends a human-readable line to the summary.
func (s *Summary) AddLine(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, line)
}

// AddLinef formats and appends a line to the summary.
func (s *Summary) AddLinef(format string, args ...any) {
	s.AddLine(fmt.Sprintf(format, args...))
}

// AddWarning records a warning in the summary and diagnostic collector.
func (s *Summary) AddWarning(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	s.mu.Lock()
	s.warnings = append(s.warnings, msg)
	diag := s.diag
	s.mu.Unlock()
	if diag != nil {
		diag.addWarning(msg)
	}
}

// AddWarningf formats and records a warning in the summary.
func (s *Summary) AddWarningf(format string, args ...any) {
	s.AddWarning(fmt.Sprintf(format, args...))
}

// AddError records a non-fatal or partial error in the summary and diagnostic collector.
func (s *Summary) AddError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.errors = append(s.errors, err.Error())
	diag := s.diag
	s.mu.Unlock()
	if diag != nil {
		diag.addError(err.Error())
	}
}

// SummarySnapshot is a point-in-time immutable view of a Summary.
type SummarySnapshot struct {
	Title    string           `json:"title"`
	Status   string           `json:"status"`
	Started  time.Time        `json:"started"`
	Duration string           `json:"duration"`
	Error    string           `json:"error,omitempty"`
	Counters map[string]int64 `json:"counters,omitempty"`
	Fields   map[string]any   `json:"fields,omitempty"`
	Lines    []string         `json:"lines,omitempty"`
	Warnings []string         `json:"warnings,omitempty"`
	Errors   []string         `json:"errors,omitempty"`
}

// Snapshot returns a thread-safe copy of the current summary state.
func (s *Summary) Snapshot() SummarySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	counters := make(map[string]int64, len(s.counters))
	maps.Copy(counters, s.counters)
	fields := make(map[string]any, len(s.fields))
	maps.Copy(fields, s.fields)
	return SummarySnapshot{
		Title:    s.title,
		Status:   s.status,
		Started:  s.started,
		Duration: time.Since(s.started).Round(time.Millisecond).String(),
		Error:    s.errMsg,
		Counters: counters,
		Fields:   fields,
		Lines:    append([]string(nil), s.lines...),
		Warnings: append([]string(nil), s.warnings...),
		Errors:   append([]string(nil), s.errors...),
	}
}

// RenderText formats the summary as pipe-friendly plain text.
func (s *Summary) RenderText() string {
	snap := s.Snapshot()
	var buf strings.Builder
	title := snap.Title
	if title == "" {
		title = s.app.name
	}
	if s.app.version != "" && s.app.version != "dev" {
		title = title + " " + s.app.version
	}
	fmt.Fprintf(&buf, "=== %s [%s] (%s) ===\n", title, snap.Status, snap.Duration)
	if snap.Error != "" {
		fmt.Fprintf(&buf, "error: %s\n", snap.Error)
	}
	if len(snap.Counters) > 0 {
		for _, k := range slices.Sorted(maps.Keys(snap.Counters)) {
			fmt.Fprintf(&buf, "%s: %d\n", k, snap.Counters[k])
		}
	}
	if len(snap.Fields) > 0 {
		for _, k := range slices.Sorted(maps.Keys(snap.Fields)) {
			fmt.Fprintf(&buf, "%s: %v\n", k, snap.Fields[k])
		}
	}
	for _, line := range snap.Lines {
		fmt.Fprintln(&buf, line)
	}
	for _, warnLine := range snap.Warnings {
		fmt.Fprintf(&buf, "warning: %s\n", warnLine)
	}
	for _, errLine := range snap.Errors {
		fmt.Fprintf(&buf, "item_error: %s\n", errLine)
	}
	return buf.String()
}

// RenderJSON formats the summary as single-line JSON for piping to jq/other tools.
func (s *Summary) RenderJSON() (string, error) {
	b, err := json.Marshal(s.Snapshot())
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

func defaultShouldEmail(snap SummarySnapshot) bool {
	if snap.Error != "" || len(snap.Lines) > 0 || len(snap.Errors) > 0 || len(snap.Warnings) > 0 {
		return true
	}
	for _, v := range snap.Counters {
		if v != 0 {
			return true
		}
	}
	return false
}

func (s *Summary) shouldSendEmail(snap SummarySnapshot) bool {
	s.mu.Lock()
	fn := s.shouldEmail
	s.mu.Unlock()
	if fn != nil {
		return fn(snap)
	}
	return defaultShouldEmail(snap)
}

func (s *Summary) flush() error {
	s.mu.Lock()
	disabled := s.disabled
	s.mu.Unlock()
	if disabled {
		return nil
	}

	format := strings.ToLower(strings.TrimSpace(s.cfg.GetString("summary-format")))
	var rendered string
	switch format {
	case "none":
		return nil
	case "json":
		var err error
		rendered, err = s.RenderJSON()
		if err != nil {
			return err
		}
	default: // "text" (validated by flag rules)
		rendered = s.RenderText()
	}

	if _, err := fmt.Fprint(s.app.stdout, rendered); err != nil {
		return err
	}

	if s.app.noDefaultFlags {
		return nil
	}
	recipients := s.cfg.GetStrings("summary-email-to")
	if len(recipients) == 0 || s.app.mailer == nil {
		return nil
	}

	snap := s.Snapshot()
	if !s.cfg.GetBool("always-email-summary") && !s.shouldSendEmail(snap) {
		return nil
	}

	title := snap.Title
	if title == "" {
		title = s.app.name
	}
	host := s.app.hostName()
	label := formatEmailLabel(title, host)
	subject := fmt.Sprintf("[%s] %s (%s)", snap.Status, label, snap.Duration)
	body := formatHostPrefix(host) + rendered
	return s.app.mailer.SendSummary(subject, body, strings.Join(recipients, ", "))
}

func (a *App) hostName() string {
	fn := a.hostname
	if fn == nil {
		fn = os.Hostname
	}
	host, err := fn()
	if err != nil {
		slog.Debug("hostname lookup failed", "err", err)
		return ""
	}
	return strings.TrimSpace(host)
}

func flushDiagEmails(app *App, cfg *appconf.Config, diag *diagCollector) error {
	if app.noDefaultFlags || app.mailer == nil || diag == nil {
		return nil
	}
	warnings, errs := diag.snapshot()
	host := app.hostName()
	label := formatEmailLabel(app.name, host)
	prefix := formatHostPrefix(host)

	if errTo := cfg.GetStrings("error-email-to"); len(errTo) > 0 && len(errs) > 0 {
		subject := fmt.Sprintf("[error] %s (%d error(s))", label, len(errs))
		if err := app.mailer.SendSummary(subject, prefix+formatDiagBody("Errors", errs), strings.Join(errTo, ", ")); err != nil {
			return err
		}
	}
	if warnTo := cfg.GetStrings("warn-email-to"); len(warnTo) > 0 && len(warnings) > 0 {
		subject := fmt.Sprintf("[warn] %s (%d warning(s))", label, len(warnings))
		if err := app.mailer.SendSummary(subject, prefix+formatDiagBody("Warnings", warnings), strings.Join(warnTo, ", ")); err != nil {
			return err
		}
	}
	return nil
}

func formatEmailLabel(title, host string) string {
	if host == "" {
		return title
	}
	return title + "@" + host
}

func formatHostPrefix(host string) string {
	if host == "" {
		return ""
	}
	return "host: " + host + "\n"
}

func formatDiagBody(heading string, items []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%d):\n", heading, len(items))
	for i, item := range items {
		fmt.Fprintf(&b, "%d. %s\n", i+1, item)
	}
	return b.String()
}
