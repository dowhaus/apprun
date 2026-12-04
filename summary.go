package apprun

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/smtp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dowhaus/appconf"
)

// SummaryMailer delivers rendered run summaries over email or custom transports.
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

var headerSanitizer = strings.NewReplacer("\r", "", "\n", "")

// SendSummary formats an RFC 5322 message and sends it via SMTP.
func (m *smtpMailer) SendSummary(subject, body, toOverride string) error {
	to := m.to
	if toOverride != "" {
		var parsed []string
		for _, part := range strings.Split(toOverride, ",") {
			part = headerSanitizer.Replace(strings.TrimSpace(part))
			if part != "" {
				parsed = append(parsed, part)
			}
		}
		to = parsed
	}
	if m.host == "" || m.from == "" || len(to) == 0 {
		return fmt.Errorf("apprun: incomplete SMTP config (need host, from, and to)")
	}
	addr := net.JoinHostPort(m.host, fmt.Sprintf("%d", m.port))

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
			conn, err = tls.Dial("tcp", addr, &tls.Config{ServerName: m.host, MinVersion: tls.VersionTLS12})
		}
		if err != nil {
			return err
		}
		client, err := smtp.NewClient(conn, m.host)
		if err != nil {
			_ = conn.Close()
			return err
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
			_ = wc.Close()
			return err
		}
		if err := wc.Close(); err != nil {
			return err
		}
		return client.Quit()
	}

	return smtp.SendMail(addr, auth, m.from, to, msg.Bytes())
}

// Summary collects thread-safe counters, fields, notes, and errors during a run
// and prints/emails them via a global Defer even on crash, panic, or SIGINT.
type Summary struct {
	mu       sync.Mutex
	app      *App
	cfg      *appconf.Config
	title    string
	started  time.Time
	status   string
	errMsg   string
	disabled bool
	counters map[string]int64
	fields   map[string]any
	lines    []string
	errors   []string
}

func newSummary(title string, app *App, cfg *appconf.Config) *Summary {
	return &Summary{
		app:      app,
		cfg:      cfg,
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

// AddError records a non-fatal or partial error in the summary.
func (s *Summary) AddError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errors = append(s.errors, err.Error())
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
	Errors   []string         `json:"errors,omitempty"`
}

// Snapshot returns a thread-safe copy of the current summary state.
func (s *Summary) Snapshot() SummarySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	counters := make(map[string]int64, len(s.counters))
	for k, v := range s.counters {
		counters[k] = v
	}
	fields := make(map[string]any, len(s.fields))
	for k, v := range s.fields {
		fields[k] = v
	}
	return SummarySnapshot{
		Title:    s.title,
		Status:   s.status,
		Started:  s.started,
		Duration: time.Since(s.started).Round(time.Millisecond).String(),
		Error:    s.errMsg,
		Counters: counters,
		Fields:   fields,
		Lines:    append([]string(nil), s.lines...),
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
	case "", "text":
		rendered = s.RenderText()
	default:
		return fmt.Errorf("unknown summary format %q (expected text, json, or none)", format)
	}

	dest := strings.ToLower(strings.TrimSpace(s.cfg.GetString("summary-to")))
	switch dest {
	case "", "stdout", "email", "both":
	default:
		return fmt.Errorf("unknown summary destination %q (expected stdout, email, or both)", dest)
	}
	if dest == "" {
		dest = "stdout"
	}

	if dest == "stdout" || dest == "both" {
		if _, err := fmt.Fprint(s.app.stdout, rendered); err != nil {
			return err
		}
	}

	if dest == "email" || dest == "both" {
		if s.app.mailer == nil {
			return fmt.Errorf("summary destination %q requested, but no SummaryMailer configured", dest)
		}
		snap := s.Snapshot()
		title := snap.Title
		if title == "" {
			title = s.app.name
		}
		subject := fmt.Sprintf("[%s] %s (%s)", snap.Status, title, snap.Duration)
		if err := s.app.mailer.SendSummary(subject, rendered, s.cfg.GetString("summary-email")); err != nil {
			return err
		}
	}
	return nil
}
