package apprun_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dowhaus/appconf"
	"github.com/dowhaus/apprun"
)

func TestLazyFlagsPrecedenceAndClosure(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "app.json")
	if err := os.WriteFile(cfgPath, []byte(`{"env":"staging","workers":8,"tags":["from-file"],"ratio":2.5}`), 0644); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"MYAPP_ENV":     "from-env",
		"MYAPP_TIMEOUT": "45s",
	}
	cfg := appconf.New(
		appconf.WithEnvPrefix("MYAPP"),
		appconf.WithEnvLookup(func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		}),
	)

	var stdout, stderr bytes.Buffer
	var gotEnv, gotFromGet string
	var gotWorkers int
	var gotBig int64
	var gotRatio float64
	var gotTimeout time.Duration
	var gotTags []string
	var gotPorts []int
	var gotSleeps []time.Duration
	var gotUpdate bool

	app := apprun.NewScript(func(c *apprun.Cmd) func() error {
		workers := c.RegisterInt("workers", "w", 2, "worker count")
		big := c.RegisterInt64("big", "", 100, "int64 flag")
		ratio := c.RegisterFloat64("ratio", "", 1.0, "float64 flag")
		timeout := c.RegisterDuration("timeout", "t", 5*time.Second, "timeout")
		tags := c.RegisterStrings("tags", "", nil, "tags")
		ports := c.RegisterInts("ports", "", []int{80}, "ports")
		sleeps := c.RegisterDurations("sleeps", "", []time.Duration{time.Second}, "sleeps")

		return func() error {
			gotEnv = c.GetString("env")
			gotFromGet = c.GetString("env")
			gotWorkers = workers
			gotBig = big
			gotRatio = ratio
			gotTimeout = timeout
			gotTags = tags
			gotPorts = ports
			gotSleeps = sleeps
			gotUpdate = c.GetBool("update")
			return nil
		}
	}, "myapp", "test script",
		apprun.WithConfig(cfg),
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)

	err := app.RunArgs(context.Background(), []string{
		"-c", cfgPath,
		"--env", "prod",
		"--big", "9000000000",
		"--tags", "a,b",
		"--tags", "c",
		"--ports", "8080,8443",
		"--sleeps", "10ms,20ms",
		"-u",
	})
	if err != nil {
		t.Fatalf("RunArgs failed: %v", err)
	}

	if gotEnv != "prod" || gotFromGet != "prod" {
		t.Fatalf("expected flag to win (prod), got %q / %q", gotEnv, gotFromGet)
	}
	if gotWorkers != 8 || gotBig != 9000000000 || gotRatio != 2.5 {
		t.Fatalf("unexpected numeric flags: workers=%d big=%d ratio=%v", gotWorkers, gotBig, gotRatio)
	}
	if gotTimeout != 45*time.Second {
		t.Fatalf("expected timeout=45s from env, got %v", gotTimeout)
	}
	if !reflect.DeepEqual(gotTags, []string{"a", "b", "c"}) {
		t.Fatalf("expected tags [a b c], got %v", gotTags)
	}
	if !reflect.DeepEqual(gotPorts, []int{8080, 8443}) {
		t.Fatalf("expected ports [8080 8443], got %v", gotPorts)
	}
	if !reflect.DeepEqual(gotSleeps, []time.Duration{10 * time.Millisecond, 20 * time.Millisecond}) {
		t.Fatalf("expected sleeps [10ms 20ms], got %v", gotSleeps)
	}
	if !gotUpdate {
		t.Fatal("expected global -u / update flag to be true")
	}
}

func TestRejectsUnknownFlagUnexpectedCommandAndGlobalCollision(t *testing.T) {
	var stdout, stderr bytes.Buffer
	ranClosure := false

	app := apprun.NewCLI(func(c *apprun.Cmd) func() error {
		_ = c.RegisterString("name", "n", "world", "name")
		return func() error {
			ranClosure = true
			return nil
		}
	}, "mycli", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)

	for _, helpFlag := range []string{"--help", "-h", "--bogus"} {
		err := app.RunArgs(context.Background(), []string{helpFlag})
		if err == nil || !strings.Contains(err.Error(), "unknown flag: "+helpFlag) {
			t.Fatalf("expected unknown flag error for %s, got %v", helpFlag, err)
		}
	}
	if ranClosure {
		t.Fatal("closure must not run when unknown flag is present")
	}

	err := app.RunArgs(context.Background(), []string{"unexpected-positional"})
	if err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("expected unknown command error, got %v", err)
	}

	// Global flag collision check.
	app2 := apprun.NewCLI(func(c *apprun.Cmd) func() error {
		_ = c.RegisterBool("verbose", "v", false, "duplicate global")
		return func() error { return nil }
	}, "mycli", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := app2.RunArgs(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "global flag") {
		t.Fatalf("expected global flag conflict error, got %v", err)
	}
}

func TestSubcommandsHelpVersionAndStrictOrder(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var ranSub string

	buildApp := func() *apprun.App {
		stdout.Reset()
		stderr.Reset()
		return apprun.NewCLI(func(c *apprun.Cmd) func() error {
			_ = c.RegisterPersistentBool("check", "C", false, "persistent check")
			c.AddSubCommand("plan", "show planned drift", func(sub *apprun.Cmd) func() error {
				detail := sub.RegisterBool("detail", "d", false, "include diff")
				target := sub.RegisterString("target", "T", "", "target host")
				return func() error {
					if detail {
						ranSub = "plan:detail:" + target
					} else {
						ranSub = "plan"
					}
					return nil
				}
			})
			return nil
		}, "gofig", "declarative host config",
			apprun.WithVersion("1.2.3"),
			apprun.WithEnvPrefix("GOFIG"),
			apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
			apprun.WithSignals(),
		).AddSubCommand("status", "show status", func(sub *apprun.Cmd) func() error {
			return func() error {
				ranSub = "status"
				return nil
			}
		})
	}

	if err := buildApp().RunArgs(context.Background(), []string{"--version"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(stdout.String()) != "gofig 1.2.3" {
		t.Fatalf("unexpected version output: %q", stdout.String())
	}

	if err := buildApp().RunArgs(context.Background(), []string{"version"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(stdout.String()) != "gofig 1.2.3" {
		t.Fatalf("unexpected version subcommand output: %q", stdout.String())
	}

	// Trailing help on subcommand works; root "help plan" is rejected.
	if err := buildApp().RunArgs(context.Background(), []string{"plan", "help"}); err != nil {
		t.Fatal(err)
	}
	helpOut := stdout.String()
	if !strings.Contains(helpOut, "--detail") || !strings.Contains(helpOut, "--check") || !strings.Contains(helpOut, "--update") || !strings.Contains(helpOut, "--env") {
		t.Fatalf("help output missing expected flags:\n%s", helpOut)
	}
	if err := buildApp().RunArgs(context.Background(), []string{"help", "plan"}); err == nil || !strings.Contains(err.Error(), "gofig plan help") {
		t.Fatalf("expected hint rejecting 'help plan', got %v", err)
	}

	if err := buildApp().RunArgs(context.Background(), []string{"plan", "--detail", "-T", "host-1"}); err != nil {
		t.Fatal(err)
	}
	if ranSub != "plan:detail:host-1" {
		t.Fatalf("expected plan:detail:host-1, got %q", ranSub)
	}

	if err := buildApp().RunArgs(context.Background(), []string{"status", "--check"}); err != nil {
		t.Fatal(err)
	}
	if ranSub != "status" {
		t.Fatalf("expected status, got %q", ranSub)
	}

	if err := buildApp().RunArgs(context.Background(), []string{"nonexistent"}); err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("expected unknown subcommand error, got %v", err)
	}

	// Strict command [subcommands] [--flags]: subcommand after bool flag must fail.
	if err := buildApp().RunArgs(context.Background(), []string{"--update", "plan"}); err == nil || !strings.Contains(err.Error(), "does not take a value") {
		t.Fatalf("expected bool value rejection for misplaced subcommand, got %v", err)
	}
}

func TestDeferOrderPanicRecoveryAndSummaryFlush(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var order []string

	app := apprun.NewScript(func(c *apprun.Cmd) func() error {
		sum := c.AddSummary("sync job")
		c.Defer(func() { order = append(order, "first") })
		c.DeferErr(func() error {
			order = append(order, "second")
			return nil
		})
		return func() error {
			slog.Debug("debug log")
			slog.Info("working")
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() {
					sum.Inc("items")
				})
			}
			wg.Wait()
			sum.AddLinef("processed %d items", 4)
			sum.AddError(errors.New("partial warn"))
			panic("boom")
		}
	}, "worker", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)

	err := app.RunArgs(context.Background(), []string{"--summary-format", "json", "--log-format", "json", "-v"})
	if err == nil || apprun.ExitCode(err) != 2 {
		t.Fatalf("expected exit code 2 on panic, got err=%v code=%d", err, apprun.ExitCode(err))
	}
	if !reflect.DeepEqual(order, []string{"second", "first"}) {
		t.Fatalf("expected LIFO defer order [second first], got %v", order)
	}
	if !strings.Contains(stderr.String(), `"msg":"working"`) {
		t.Fatalf("expected JSON slog on stderr, got %q", stderr.String())
	}

	var snap apprun.SummarySnapshot
	if err := json.Unmarshal(stdout.Bytes(), &snap); err != nil {
		t.Fatalf("expected JSON summary on stdout even after panic, got %q (%v)", stdout.String(), err)
	}
	if snap.Status != "panicked" || snap.Counters["items"] != 4 || len(snap.Errors) != 1 {
		t.Fatalf("unexpected summary snapshot: %+v", snap)
	}
}

type sentEmail struct {
	subject string
	body    string
	to      string
}

type mockMailer struct {
	emails []sentEmail
}

func (m *mockMailer) SendSummary(subject, body, toOverride string) error {
	m.emails = append(m.emails, sentEmail{subject: subject, body: body, to: toOverride})
	return nil
}

func TestPipedStdinAndSummaryMailer(t *testing.T) {
	var stdout, stderr bytes.Buffer
	mailer := &mockMailer{}

	app := apprun.NewScript(func(c *apprun.Cmd) func() error {
		sum := c.AddSummary("pipe run")
		return func() error {
			if !c.HasPipedStdin() {
				return errors.New("expected piped stdin")
			}
			lines, err := c.ReadStdinLines()
			if err != nil {
				return err
			}
			sum.AddCounter("lines", int64(len(lines)))
			return nil
		}
	}, "piper", "",
		apprun.WithIO(strings.NewReader("alpha\nbeta\n"), &stdout, &stderr),
		apprun.WithSummaryMailer(mailer),
		apprun.WithSignals(),
	)

	err := app.RunArgs(context.Background(), []string{"--summary-email-to", "ops@example.com", "oncall@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "lines: 2") {
		t.Fatalf("expected summary on stdout, got %q", stdout.String())
	}
	if len(mailer.emails) != 1 || mailer.emails[0].to != "ops@example.com, oncall@example.com" || !strings.Contains(mailer.emails[0].body, "lines: 2") {
		t.Fatalf("unexpected mailer payload: %+v", mailer.emails)
	}
}

func TestSMTPMailerInMemory(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	var received strings.Builder
	done := make(chan struct{})

	go func() {
		defer close(done)
		defer serverConn.Close()
		_, _ = serverConn.Write([]byte("220 localhost ESMTP\r\n"))
		r := bufio.NewReader(serverConn)
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if inData {
				if line == ".\r\n" {
					inData = false
					_, _ = serverConn.Write([]byte("250 OK\r\n"))
					continue
				}
				received.WriteString(line)
				continue
			}
			upper := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				_, _ = serverConn.Write([]byte("250-localhost\r\n250 OK\r\n"))
			case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"):
				_, _ = serverConn.Write([]byte("250 OK\r\n"))
			case upper == "DATA":
				inData = true
				_, _ = serverConn.Write([]byte("354 End data with <CR><LF>.<CR><LF>\r\n"))
			case upper == "QUIT":
				_, _ = serverConn.Write([]byte("221 Bye\r\n"))
				return
			default:
				_, _ = serverConn.Write([]byte("250 OK\r\n"))
			}
		}
	}()

	mailer := apprun.NewSMTPMailer(
		"smtp.example.com",
		"bot@example.com",
		[]string{"default@example.com"},
		apprun.WithSMTPPort(2525),
		apprun.WithSMTPDialer(func(network, addr string) (net.Conn, error) {
			if addr != "smtp.example.com:2525" {
				t.Errorf("unexpected dial addr: %s", addr)
			}
			return clientConn, nil
		}),
	)
	if err := mailer.SendSummary("hello world", "run body", "team@example.com"); err != nil {
		t.Fatalf("SendSummary failed: %v", err)
	}
	<-done

	got := received.String()
	if !strings.Contains(got, "Subject: hello world") || !strings.Contains(got, "To: team@example.com") || !strings.Contains(got, "run body") {
		t.Fatalf("unexpected SMTP payload:\n%s", got)
	}
}

func TestServerShutdownOnContextCancel(t *testing.T) {
	var stdout, stderr bytes.Buffer
	parentCtx, cancel := context.WithCancel(context.Background())

	started := make(chan struct{})
	cleaned := false

	app := apprun.NewServer(func(c *apprun.Cmd) func() error {
		sum := c.AddSummary("server")
		c.Defer(func() { cleaned = true })
		return func() error {
			close(started)
			<-c.Context().Done()
			sum.SetField("shutdown", "graceful")
			return nil
		}
	}, "srv", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithShutdownTimeout(2*time.Second),
		apprun.WithSignals(),
	)

	done := make(chan error, 1)
	go func() {
		done <- app.RunArgs(parentCtx, nil)
	}()

	<-started
	cancel()

	if err := <-done; err != nil {
		t.Fatalf("expected clean server shutdown, got %v", err)
	}
	if !cleaned {
		t.Fatal("expected deferred cleanup to run after server shutdown")
	}
	if !strings.Contains(stdout.String(), "shutdown: graceful") || !strings.Contains(stdout.String(), "[interrupted]") {
		t.Fatalf("expected summary with graceful shutdown on stdout, got %q", stdout.String())
	}
}

func TestGlobalOptionsMultiValueAndExitCode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var gotRegion string
	var gotRetries int
	var gotWait time.Duration
	var gotZones []string
	var gotBytes string

	app := apprun.NewCLI(func(c *apprun.Cmd) func() error {
		c.AddSummary("tools")
		c.AddSubCommand("work", "do work", func(sub *apprun.Cmd) func() error {
			return func() error {
				gotRegion = sub.GetString("region")
				gotRetries = sub.GetInt("retries")
				gotWait = sub.GetDuration("wait")
				gotZones = sub.GetStrings("zones")
				b, err := sub.ReadStdinBytes()
				if err != nil {
					return err
				}
				gotBytes = string(b)
				sub.Summary().SetCounter("zones", int64(len(gotZones)))
				return nil
			}
		})
		return nil
	}, "tools", "",
		apprun.WithGlobalString("region", "", "us-east", "global region"),
		apprun.WithGlobalInt("retries", "", 3, "global retries"),
		apprun.WithGlobalDuration("wait", "", time.Second, "global wait"),
		apprun.WithGlobalStrings("zones", "", nil, "global zones"),
		apprun.WithIO(strings.NewReader("raw-bytes"), &stdout, &stderr),
		apprun.WithSignals(),
	)

	err := app.RunArgs(context.Background(), []string{
		"work",
		"--region", "eu-west",
		"--retries=5",
		"--wait", "2s",
		"--zones", "us-east-1", "us-west-2",
	})
	if err != nil {
		t.Fatalf("RunArgs failed: %v", err)
	}
	if gotRegion != "eu-west" || gotRetries != 5 || gotWait != 2*time.Second || gotBytes != "raw-bytes" || !reflect.DeepEqual(gotZones, []string{"us-east-1", "us-west-2"}) {
		t.Fatalf("unexpected values: region=%q retries=%d wait=%v zones=%v bytes=%q", gotRegion, gotRetries, gotWait, gotZones, gotBytes)
	}

	// Bare "--" is rejected as an unknown flag since positional args do not exist.
	if err := app.RunArgs(context.Background(), []string{"work", "--"}); err == nil {
		t.Fatal("expected bare -- to fail as unknown flag")
	}

	exitApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		return func() error { return apprun.NewExitError(7, errors.New("custom exit")) }
	}, "exact", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	err = exitApp.RunArgs(context.Background(), nil)
	if apprun.ExitCode(err) != 7 {
		t.Fatalf("expected exit code 7, got %d (%v)", apprun.ExitCode(err), err)
	}
}

func TestRunWithArgsExitAndOSArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	exitCode := -1

	app := apprun.NewScript(func(c *apprun.Cmd) func() error {
		return func() error { return nil }
	}, "demo", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithArgs("--version"),
		apprun.WithVersion("2.0.0"),
		apprun.WithExit(func(code int) { exitCode = code }),
		apprun.WithSignals(),
	)
	app.Run()
	if exitCode != -1 || strings.TrimSpace(stdout.String()) != "demo 2.0.0" {
		t.Fatalf("unexpected Run success: exit=%d out=%q", exitCode, stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	exitCode = -1
	failApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		return func() error { return apprun.NewExitError(5, nil) }
	}, "demo", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithArgs(),
		apprun.WithExit(func(code int) { exitCode = code }),
		apprun.WithSignals(),
	)
	failApp.Run()
	if exitCode != 5 || !strings.Contains(stderr.String(), "exit status 5") {
		t.Fatalf("unexpected Run failure: exit=%d err=%q", exitCode, stderr.String())
	}

	if apprun.ExitCode(nil) != 0 {
		t.Fatalf("expected ExitCode(nil) == 0")
	}
	baseErr := errors.New("underlying")
	exitErr := apprun.NewExitError(3, baseErr)
	if !errors.Is(exitErr, baseErr) || apprun.ExitCode(baseErr) != 1 {
		t.Fatalf("expected Unwrap and default ExitCode(1)")
	}

	// Test default OS signals path (no WithSignals override).
	stdout.Reset()
	sigApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		return func() error { return nil }
	}, "sig", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
	)
	if err := sigApp.RunArgs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	// Test RunErr() reading os.Args and empty app name fallback, plus compile-time Version fallback.
	origArgs := os.Args
	origVer := apprun.Version
	t.Cleanup(func() {
		os.Args = origArgs
		apprun.Version = origVer
	})

	apprun.Version = ""
	os.Args = []string{"/tmp/mybin", "--version"}
	stdout.Reset()
	osApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		return func() error { return nil }
	}, "", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := osApp.RunErr(); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(stdout.String()) != "mybin dev" {
		t.Fatalf("expected mybin dev, got %q", stdout.String())
	}

	os.Args = []string{"/tmp/mybin"}
	if err := osApp.RunErr(); err != nil {
		t.Fatal(err)
	}

	// Missing root command and nil parent context.
	var nilCtx context.Context
	noRoot := apprun.NewScript(nil, "empty", "", apprun.WithSignals())
	if err := noRoot.RunArgs(nilCtx, nil); err == nil {
		t.Fatal("expected error with no root command")
	}
	if err := osApp.RunArgs(nilCtx, nil); err != nil {
		t.Fatalf("expected nil parentCtx to succeed, got %v", err)
	}
}

func TestConfigDotEnvLogLevelsIOAndGetters(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("DOTAPP_MSG=hello-dotenv\n"), 0644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	var gotMsg string
	var gotI64 int64
	var gotF64 float64
	var gotStrs []string
	var gotInts []int
	var gotDurs []time.Duration

	app := apprun.NewScript(func(c *apprun.Cmd) func() error {
		_ = c.RegisterString("msg", "m", "def", "message")
		_ = c.RegisterInt64("i64", "", 42, "int64")
		_ = c.RegisterFloat64("f64", "", 1.5, "float64")
		_ = c.RegisterStrings("strs", "", []string{"x"}, "strings")
		_ = c.RegisterInts("ints", "", []int{1}, "ints")
		_ = c.RegisterDurations("durs", "", []time.Duration{time.Second}, "durs")
		return func() error {
			if c.Config() == nil || c.Stdin() == nil || c.Stdout() == nil || c.Stderr() == nil {
				return errors.New("expected non-nil Config and IO")
			}
			gotMsg = c.GetString("msg")
			gotI64 = c.GetInt64("i64")
			gotF64 = c.GetFloat64("f64")
			gotStrs = c.GetStrings("strs")
			gotInts = c.GetInts("ints")
			gotDurs = c.GetDurations("durs")
			c.Logger().Warn("warn msg")
			c.Logger().Error("err msg")
			return nil
		}
	}, "dotapp", "",
		apprun.WithAutoDotEnv(true),
		apprun.WithIO(strings.NewReader("in"), &stdout, &stderr),
		apprun.WithSignals(),
	)

	if err := app.RunArgs(context.Background(), []string{"--log-level", "warn"}); err != nil {
		t.Fatal(err)
	}
	if gotMsg != "hello-dotenv" || gotI64 != 42 || gotF64 != 1.5 ||
		!reflect.DeepEqual(gotStrs, []string{"x"}) ||
		!reflect.DeepEqual(gotInts, []int{1}) ||
		!reflect.DeepEqual(gotDurs, []time.Duration{time.Second}) {
		t.Fatalf("unexpected getters: msg=%q i64=%d f64=%v strs=%v ints=%v durs=%v",
			gotMsg, gotI64, gotF64, gotStrs, gotInts, gotDurs)
	}
	if !strings.Contains(stderr.String(), "warn msg") {
		t.Fatalf("expected warn log, got %q", stderr.String())
	}

	stderr.Reset()
	if err := app.RunArgs(context.Background(), []string{"--log-level", "debug"}); err != nil {
		t.Fatal(err)
	}

	stderr.Reset()
	if err := app.RunArgs(context.Background(), []string{"--log-level", "error", "-q"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "warn msg") || !strings.Contains(stderr.String(), "err msg") {
		t.Fatalf("expected only error log with -q, got %q", stderr.String())
	}

	// Missing config file and -c missing value.
	if err := app.RunArgs(context.Background(), []string{"-c", filepath.Join(dir, "missing.json")}); err == nil {
		t.Fatal("expected error for missing config file")
	}
	if err := app.RunArgs(context.Background(), []string{"-c"}); err == nil {
		t.Fatal("expected error for -c without value")
	}

	// .env as a directory triggers LoadDotEnvIfExists error.
	badDir := t.TempDir()
	t.Chdir(badDir)
	if err := os.Mkdir(filepath.Join(badDir, ".env"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := app.RunArgs(context.Background(), nil); err == nil {
		t.Fatal("expected error when .env is a directory")
	}

	// HasPipedStdin with real *os.File pipe and closed *os.File.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	var pipedOpen, pipedClosed bool
	pipeApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		return func() error {
			pipedOpen = c.HasPipedStdin()
			_ = pr.Close()
			pipedClosed = c.HasPipedStdin()
			return nil
		}
	}, "pipe", "",
		apprun.WithIO(pr, &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := pipeApp.RunArgs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !pipedOpen || pipedClosed {
		t.Fatalf("expected pipedOpen=true pipedClosed=false, got %v %v", pipedOpen, pipedClosed)
	}
}

func TestFlagParsingClustersErrorsAndCollisions(t *testing.T) {
	var stdout, stderr bytes.Buffer

	// Test bool=false, float64 CLI flag, short -s=val, short cluster -vv, and unconsumed flag.
	var gotBool bool
	var gotFloat float64
	var gotShort string
	var gotTags []string
	app := apprun.NewScript(func(c *apprun.Cmd) func() error {
		gotBool = c.RegisterBool("flag", "f", true, "bool flag")
		gotFloat = c.RegisterFloat64("rate", "r", 0, "float flag")
		gotShort = c.RegisterString("short", "s", "", "short flag")
		gotTags = c.RegisterStrings("tags", "t", nil, "tags")
		return func() error { return nil }
	}, "flags", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := app.RunArgs(context.Background(), []string{"-f=false", "--rate", "3.25", "-s=ok", "-vf", "--tags", "one", "two", "three"}); err != nil {
		t.Fatal(err)
	}
	if !gotBool || gotFloat != 3.25 || gotShort != "ok" || !reflect.DeepEqual(gotTags, []string{"one", "two", "three"}) {
		t.Fatalf("unexpected flag parse: bool=%v float=%v short=%q tags=%v", gotBool, gotFloat, gotShort, gotTags)
	}
	if err := app.RunArgs(context.Background(), []string{"--flag=false", "-vv"}); err != nil {
		t.Fatal(err)
	}
	if gotBool {
		t.Fatalf("expected gotBool=false")
	}
	if err := app.RunArgs(context.Background(), []string{"--unknown"}); err == nil {
		t.Fatal("expected unknown flag error")
	}

	// Test invalid CLI flag values and missing values.
	badArgs := [][]string{
		{"--flag=notbool"},
		{"--rate"},
		{"-s"},
		{"--rate", "notfloat"},
		{"--count", "notint"},
		{"--ints", "1,,bad"},
		{"--durs", "1s,,bad"},
	}
	for _, args := range badArgs {
		badApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
			_ = c.RegisterBool("flag", "f", false, "")
			_ = c.RegisterFloat64("rate", "r", 0, "")
			_ = c.RegisterString("short", "s", "", "")
			_ = c.RegisterInt("count", "", 0, "")
			_ = c.RegisterInts("ints", "", nil, "")
			_ = c.RegisterDurations("durs", "", nil, "")
			return func() error { return nil }
		}, "bad", "",
			apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
			apprun.WithSignals(),
		)
		if err := badApp.RunArgs(context.Background(), args); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}

	// Invalid config value for typed lookup.
	cfg := appconf.New()
	cfg.SetDefault("count", 1)
	cfg.Set("count", "not-an-int", appconf.SourceFile)
	cfgApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		_ = c.RegisterInt("count", "", 1, "")
		return func() error { return nil }
	}, "cfgerr", "",
		apprun.WithConfig(cfg),
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := cfgApp.RunArgs(context.Background(), nil); err == nil {
		t.Fatal("expected config lookup error")
	}

	// Config precedence excluding SourceDefault hits lookupOrDefault !ok fallback.
	noDefCfg := appconf.New(appconf.WithPrecedence(appconf.SourceFlag))
	noDefApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		v := c.RegisterString("item", "", "fallback", "item")
		return func() error {
			if v != "fallback" {
				return errors.New("expected fallback")
			}
			return nil
		}
	}, "nodef", "",
		apprun.WithConfig(noDefCfg),
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := noDefApp.RunArgs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	// Global flag registration collision via WithGlobalString.
	globalConflict := apprun.NewScript(func(c *apprun.Cmd) func() error { return nil }, "gc", "",
		apprun.WithGlobalString("version", "", "", "dup"),
		apprun.WithSignals(),
	)
	if err := globalConflict.RunArgs(context.Background(), nil); err == nil {
		t.Fatal("expected global flag collision error")
	}

	// Registration validation errors: empty name, multi-char short, short conflict with global,
	// duplicate long name, duplicate short name.
	regCases := []func(c *apprun.Cmd){
		func(c *apprun.Cmd) { _ = c.RegisterString("", "", "", "") },
		func(c *apprun.Cmd) { _ = c.RegisterString("foo", "ab", "", "") },
		func(c *apprun.Cmd) { _ = c.RegisterBool("myver", "V", false, "") },
		func(c *apprun.Cmd) {
			_ = c.RegisterString("dup", "", "", "")
			_ = c.RegisterString("dup", "", "", "")
		},
		func(c *apprun.Cmd) {
			_ = c.RegisterString("one", "x", "", "")
			_ = c.RegisterString("two", "x", "", "")
		},
	}
	for i, fn := range regCases {
		rApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
			fn(c)
			return func() error { return nil }
		}, "reg", "", apprun.WithSignals())
		if err := rApp.RunArgs(context.Background(), nil); err == nil {
			t.Fatalf("case %d: expected flag registration error", i)
		}
	}

	// Singular flag with 2 values, plural flag with 0 values, and inline=val followed by stray value must fail.
	arityBad := [][]string{
		{"--short", "a", "b"},
		{"--tags"},
		{"--short=a", "extra"},
		{"--flag", "extra"},
		{"-vf", "extra"},
	}
	for _, args := range arityBad {
		if err := app.RunArgs(context.Background(), args); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}
}

func TestSubcommandsHelpInheritedFlagsAndStrictParsing(t *testing.T) {
	var stdout, stderr bytes.Buffer

	makeCLI := func() *apprun.App {
		stdout.Reset()
		stderr.Reset()
		return apprun.NewCLI(func(c *apprun.Cmd) func() error {
			c.AddSummary("cli")
			_ = c.RegisterPersistentBool("root-flag", "r", true, "root non-zero flag")
			_ = c.RegisterBool("local-only", "L", false, "root local only")
			c.AddSubCommand("group", "group cmd", func(g *apprun.Cmd) func() error {
				g.AddSubCommand("leaf", "leaf cmd", func(l *apprun.Cmd) func() error {
					_ = l.RegisterString("leaf-opt", "", "abc", "leaf opt")
					_ = l.RegisterStrings("leaf-tags", "", nil, "leaf tags")
					_ = l.RegisterBool("local-only", "L", false, "leaf local override")
					return func() error { return nil }
				})
				return nil
			})
			c.AddSubCommand("bad", "bad cmd", func(b *apprun.Cmd) func() error {
				_ = b.RegisterString("", "", "", "")
				return nil
			})
			return func() error {
				return nil
			}
		}, "cli", "",
			apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
			apprun.WithSignals(),
		)
	}

	// 3-level hierarchy: group has no local flags, leaf help displays Inherited Flags from root
	// (only persistent flags, never local-only).
	if err := makeCLI().RunArgs(context.Background(), []string{"group", "leaf", "help"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "Inherited Flags:") || !strings.Contains(stdout.String(), "--root-flag") || strings.Contains(stdout.String(), "--local-only\troot") {
		t.Fatalf("expected Inherited Flags (persistent only) in leaf help, got:\n%s", stdout.String())
	}

	// Group help also works (`group help`) and lists `help` under Commands.
	if err := makeCLI().RunArgs(context.Background(), []string{"group", "help"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "help") || !strings.Contains(stdout.String(), "leaf") {
		t.Fatalf("expected group help to list leaf and help, got:\n%s", stdout.String())
	}

	// Root local flag rejected on child that doesn't define it, allowed on leaf that redefines it.
	if err := makeCLI().RunArgs(context.Background(), []string{"group", "--local-only"}); err == nil {
		t.Fatal("expected root local-only flag to be rejected on group")
	}
	if err := makeCLI().RunArgs(context.Background(), []string{"group", "leaf", "-L"}); err != nil {
		t.Fatalf("expected leaf to accept its own -L flag, got %v", err)
	}

	// Root help via "help" subcommand, invoking group with no subcommand, and --version.
	if err := makeCLI().RunArgs(context.Background(), []string{"help"}); err != nil {
		t.Fatal(err)
	}
	if err := makeCLI().RunArgs(context.Background(), []string{"group"}); err != nil {
		t.Fatal(err)
	}
	if err := makeCLI().RunArgs(context.Background(), []string{"--version"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(stdout.String()) != "cli dev" {
		t.Fatalf("expected 'cli dev', got %q", stdout.String())
	}

	// Unknown help topic, extra token after version/subcmd help, and broken subcommand.
	if err := makeCLI().RunArgs(context.Background(), []string{"help", "nope"}); err == nil {
		t.Fatal("expected unknown help topic error")
	}
	if err := makeCLI().RunArgs(context.Background(), []string{"group", "help", "leaf"}); err == nil {
		t.Fatal("expected unexpected argument after help error")
	}
	if err := makeCLI().RunArgs(context.Background(), []string{"bad"}); err == nil {
		t.Fatal("expected subcommand registration error in run")
	}

	// Nil closure with no subcommands succeeds.
	nilClosureApp := apprun.NewScript(func(c *apprun.Cmd) func() error { return nil }, "nilc", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := nilClosureApp.RunArgs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	// AddSubCommand validation errors (help reserved on subcommands too, version on root).
	cmdErrCases := []func(c *apprun.Cmd){
		func(c *apprun.Cmd) { c.AddSubCommand("  ", "", func(*apprun.Cmd) func() error { return nil }) },
		func(c *apprun.Cmd) { c.AddSubCommand("nilfn", "", nil) },
		func(c *apprun.Cmd) { c.AddSubCommand("help", "", func(*apprun.Cmd) func() error { return nil }) },
		func(c *apprun.Cmd) { c.AddSubCommand("version", "", func(*apprun.Cmd) func() error { return nil }) },
		func(c *apprun.Cmd) {
			c.AddSubCommand("dup", "", func(*apprun.Cmd) func() error { return nil })
			c.AddSubCommand("dup", "", func(*apprun.Cmd) func() error { return nil })
		},
	}
	for i, fn := range cmdErrCases {
		app := apprun.NewCLI(func(c *apprun.Cmd) func() error {
			fn(c)
			return nil
		}, "cmderr", "", apprun.WithSignals())
		if err := app.RunArgs(context.Background(), nil); err == nil {
			t.Fatalf("case %d: expected AddSubCommand error", i)
		}
	}
}

func TestDeferSummaryEdgesAndServerLifecycle(t *testing.T) {
	var stdout, stderr bytes.Buffer

	// Defer(nil), DeferErr(nil), panic in defer, DeferErr error, and AddSummary idempotency.
	app := apprun.NewScript(func(c *apprun.Cmd) func() error {
		s1 := c.AddSummary("")
		s2 := c.AddSummary("ignored")
		if s1 != s2 {
			t.Fatal("expected AddSummary to return existing Summary")
		}
		s1.AddError(nil)
		s1.AddError(errors.New("nonfatal"))
		c.AddError(errors.New("via-cmd"))
		c.AddWarning("cmd-warn")
		s1.AddWarning("")
		s1.AddWarningf("careful #%d", 1)
		s1.AddLine("summary note")
		s1.SetCounter("c", 7)
		s1.SetField("k", "v")
		c.Defer(nil)
		c.DeferErr(nil)
		c.Defer(func() { panic("defer boom") })
		c.DeferErr(func() error { return errors.New("cleanup err") })
		return func() error { return nil }
	}, "defers", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	err := app.RunArgs(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "cleanup err") {
		t.Fatalf("expected cleanup err, got %v", err)
	}
	if !strings.Contains(stdout.String(), "=== defers [ok]") ||
		!strings.Contains(stdout.String(), "c: 7") ||
		!strings.Contains(stdout.String(), "summary note") ||
		!strings.Contains(stdout.String(), "warning: careful #1") ||
		!strings.Contains(stdout.String(), "item_error: nonfatal") {
		t.Fatalf("unexpected summary text:\n%s", stdout.String())
	}

	// Solo panic in defer sets firstErr directly.
	soloDefer := apprun.NewScript(func(c *apprun.Cmd) func() error {
		c.Defer(func() { panic("solo boom") })
		return func() error { return nil }
	}, "solodefer", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := soloDefer.RunArgs(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "solo boom") {
		t.Fatalf("expected solo defer panic error, got %v", err)
	}

	// Empty summary title with --always-email-summary falls back to app name in subject.
	mailOk := &mockMailer{}
	emptyTitleMail := apprun.NewScript(func(c *apprun.Cmd) func() error {
		c.AddSummary("")
		return func() error { return nil }
	}, "mailapp", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSummaryMailer(mailOk),
		apprun.WithSignals(),
	)
	if err := emptyTitleMail.RunArgs(context.Background(), []string{"--summary-email-to", "ops@example.com", "--always-email-summary"}); err != nil {
		t.Fatal(err)
	}
	if len(mailOk.emails) != 1 || !strings.Contains(mailOk.emails[0].subject, "mailapp") {
		t.Fatalf("expected app name fallback in subject, got %+v", mailOk.emails)
	}

	writeFailApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		c.AddSummary("wfail")
		return func() error { return nil }
	}, "wfail", "",
		apprun.WithIO(strings.NewReader(""), errWriter{}, &stderr),
		apprun.WithSignals(),
	)
	if err := writeFailApp.RunArgs(context.Background(), nil); err == nil {
		t.Fatal("expected stdout write failure")
	}

	// Summary format none / invalid / json error / missing mailer / mailer error.
	failingMailer := &errMailer{err: errors.New("smtp down")}
	for _, tc := range []struct {
		name    string
		args    []string
		mailer  apprun.SummaryMailer
		badJSON bool
		wantErr string
	}{
		{name: "none", args: []string{"--summary-format", "none"}},
		{name: "bad-format", args: []string{"--summary-format", "xml"}, wantErr: "invalid value"},
		{name: "always-without-to", args: []string{"--always-email-summary"}, wantErr: "requires --summary-email-to"},
		{name: "no-mailer", args: []string{"--summary-email-to", "ops@example.com"}, wantErr: "no SummaryMailer configured"},
		{name: "mailer-err", args: []string{"--summary-email-to", "ops@example.com", "--always-email-summary"}, mailer: failingMailer, wantErr: "smtp down"},
		{name: "json-err", args: []string{"--summary-format", "json"}, badJSON: true, wantErr: "unsupported type"},
	} {
		stdout.Reset()
		sApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
			sum := c.AddSummary("sum")
			if tc.badJSON {
				sum.SetField("bad", make(chan int))
			}
			return func() error { return nil }
		}, "sum", "",
			apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
			apprun.WithSummaryMailer(tc.mailer),
			apprun.WithSignals(),
		)
		got := sApp.RunArgs(context.Background(), tc.args)
		if tc.wantErr == "" && got != nil {
			t.Fatalf("%s: unexpected err %v", tc.name, got)
		}
		if tc.wantErr != "" && (got == nil || !strings.Contains(got.Error(), tc.wantErr)) {
			t.Fatalf("%s: expected %q, got %v", tc.name, tc.wantErr, got)
		}
	}

	// Interrupted run with non-nil return error sets [interrupted].
	stdout.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	intApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		c.AddSummary("int")
		return func() error {
			cancel()
			return errors.New("aborted")
		}
	}, "int", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := intApp.RunArgs(ctx, nil); err == nil {
		t.Fatal("expected aborted error")
	}
	if !strings.Contains(stdout.String(), "[interrupted]") {
		t.Fatalf("expected [interrupted] in summary, got %q", stdout.String())
	}

	// ModeServer: error return, panic, and shutdown timeout.
	errSrv := apprun.NewServer(func(c *apprun.Cmd) func() error {
		return func() error { return errors.New("bind failed") }
	}, "srv", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := errSrv.RunArgs(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "bind failed") {
		t.Fatalf("expected bind failed, got %v", err)
	}

	stdout.Reset()
	panicSrv := apprun.NewServer(func(c *apprun.Cmd) func() error {
		c.AddSummary("srv")
		return func() error { panic("srv boom") }
	}, "srv", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := panicSrv.RunArgs(context.Background(), nil); apprun.ExitCode(err) != 2 {
		t.Fatalf("expected exit code 2, got %v", err)
	}
	if !strings.Contains(stdout.String(), "[panicked]") {
		t.Fatalf("expected [panicked] summary for server panic, got %q", stdout.String())
	}

	timeoutCtx, timeoutCancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	timeoutSrv := apprun.NewServer(func(c *apprun.Cmd) func() error {
		return func() error {
			close(started)
			<-release
			return nil
		}
	}, "srv", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithShutdownTimeout(20*time.Millisecond),
		apprun.WithSignals(),
	)
	done := make(chan error, 1)
	go func() { done <- timeoutSrv.RunArgs(timeoutCtx, nil) }()
	<-started
	timeoutCancel()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected shutdown timeout error, got %v", err)
	}
	close(release)
}

type errMailer struct{ err error }

func (m *errMailer) SendSummary(string, string, string) error { return m.err }

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestSMTPMailerErrorAndAuthPaths(t *testing.T) {
	// Incomplete config.
	if err := apprun.NewSMTPMailer("", "a@b", []string{"c@d"}).SendSummary("s", "b", ""); err == nil {
		t.Fatal("expected incomplete SMTP config error")
	}

	// Empty toOverride after trimming.
	if err := apprun.NewSMTPMailer("smtp.example.com", "a@b", []string{"c@d"}).SendSummary("s", "b", " , "); err == nil {
		t.Fatal("expected incomplete SMTP config error on empty toOverride")
	}

	// Dialer error, TLS dial error, and default smtp.SendMail dial error.
	if err := apprun.NewSMTPMailer("smtp.example.com", "a@b", []string{"c@d"},
		apprun.WithSMTPDialer(func(string, string) (net.Conn, error) { return nil, errors.New("dial fail") }),
	).SendSummary("s", "b", ""); err == nil {
		t.Fatal("expected dial fail error")
	}
	if err := apprun.NewSMTPMailer("127.0.0.1", "a@b", []string{"c@d"},
		apprun.WithSMTPPort(1),
		apprun.WithSMTPTLS(true),
	).SendSummary("s", "b", ""); err == nil {
		t.Fatal("expected TLS dial error")
	}
	if err := apprun.NewSMTPMailer("127.0.0.1", "a@b", []string{"c@d"},
		apprun.WithSMTPPort(1),
	).SendSummary("s", "b", "x@y.com, , z@y.com"); err == nil {
		t.Fatal("expected SendMail dial error")
	}

	// Cover NewClient, Auth, Mail, Rcpt, Data, wc.Write, wc.Close, Quit error branches via net.Pipe.
	runPipe := func(withAuth bool, body string, handler func(net.Conn)) error {
		s, c := net.Pipe()
		go func() {
			defer s.Close()
			handler(s)
		}()
		opts := []apprun.SMTPOption{
			apprun.WithSMTPDialer(func(string, string) (net.Conn, error) { return c, nil }),
		}
		if withAuth {
			opts = append(opts, apprun.WithSMTPAuth("user", "pass"))
		}
		return apprun.NewSMTPMailer("localhost", "a@b", []string{"c@d"}, opts...).SendSummary("subj", body, "")
	}

	// 1. NewClient error (server closes immediately).
	if err := runPipe(false, "b", func(s net.Conn) {}); err == nil {
		t.Fatal("expected NewClient error")
	}
	// 2. Auth error (server does not advertise AUTH PLAIN).
	if err := runPipe(true, "b", func(s net.Conn) {
		_, _ = s.Write([]byte("220 localhost ESMTP\r\n"))
		r := bufio.NewReader(s)
		_, _ = r.ReadString('\n')
		_, _ = s.Write([]byte("250 OK\r\n"))
	}); err == nil {
		t.Fatal("expected Auth error")
	}
	// 3. Mail error.
	if err := runPipe(false, "b", func(s net.Conn) {
		_, _ = s.Write([]byte("220 localhost ESMTP\r\n"))
		r := bufio.NewReader(s)
		_, _ = r.ReadString('\n')
		_, _ = s.Write([]byte("250 OK\r\n"))
		_, _ = r.ReadString('\n')
		_, _ = s.Write([]byte("550 bad sender\r\n"))
	}); err == nil {
		t.Fatal("expected Mail error")
	}
	// 4. Rcpt error.
	if err := runPipe(false, "b", func(s net.Conn) {
		_, _ = s.Write([]byte("220 localhost ESMTP\r\n"))
		r := bufio.NewReader(s)
		_, _ = r.ReadString('\n')
		_, _ = s.Write([]byte("250 OK\r\n"))
		_, _ = r.ReadString('\n')
		_, _ = s.Write([]byte("250 OK\r\n"))
		_, _ = r.ReadString('\n')
		_, _ = s.Write([]byte("550 bad rcpt\r\n"))
	}); err == nil {
		t.Fatal("expected Rcpt error")
	}
	// 5. Data error.
	if err := runPipe(false, "b", func(s net.Conn) {
		_, _ = s.Write([]byte("220 localhost ESMTP\r\n"))
		r := bufio.NewReader(s)
		for range 3 {
			_, _ = r.ReadString('\n')
			_, _ = s.Write([]byte("250 OK\r\n"))
		}
		_, _ = r.ReadString('\n')
		_, _ = s.Write([]byte("550 no data\r\n"))
	}); err == nil {
		t.Fatal("expected Data error")
	}
	// 6. wc.Write error (large body > 8KB, server closes mid-DATA).
	if err := runPipe(false, strings.Repeat("x", 16384), func(s net.Conn) {
		_, _ = s.Write([]byte("220 localhost ESMTP\r\n"))
		r := bufio.NewReader(s)
		for range 3 {
			_, _ = r.ReadString('\n')
			_, _ = s.Write([]byte("250 OK\r\n"))
		}
		_, _ = r.ReadString('\n')
		_, _ = s.Write([]byte("354 Go\r\n"))
	}); err == nil {
		t.Fatal("expected wc.Write error")
	}
	// 7. wc.Close error (server rejects end-of-DATA ".").
	if err := runPipe(false, "small", func(s net.Conn) {
		_, _ = s.Write([]byte("220 localhost ESMTP\r\n"))
		r := bufio.NewReader(s)
		for range 3 {
			_, _ = r.ReadString('\n')
			_, _ = s.Write([]byte("250 OK\r\n"))
		}
		_, _ = r.ReadString('\n')
		_, _ = s.Write([]byte("354 Go\r\n"))
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if line == ".\r\n" {
				_, _ = s.Write([]byte("554 rejected\r\n"))
				return
			}
		}
	}); err == nil {
		t.Fatal("expected wc.Close error")
	}
}

func TestWithNoDefaultFlagsAndPersistentFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer

	minApp := apprun.NewCLI(func(c *apprun.Cmd) func() error {
		envVal := c.RegisterString("env", "e", "custom", "custom env flag")
		cfgVal := c.RegisterBool("config", "c", false, "custom bool c")
		return func() error {
			if envVal != "prod" || !cfgVal || !c.GetBool("custom-global") {
				return errors.New("expected custom -e, -c, and global bool without default global collisions")
			}
			return nil
		}
	}, "minimal", "initial desc",
		apprun.WithDescription("overridden desc"),
		apprun.WithGlobalBool("custom-global", "", false, "custom global bool"),
		apprun.WithNoDefaultFlags(),
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := minApp.RunArgs(context.Background(), []string{"-e", "prod", "-c", "--custom-global"}); err != nil {
		t.Fatalf("WithNoDefaultFlags failed: %v", err)
	}
	if err := minApp.RunArgs(context.Background(), []string{"help", "--bogus"}); err == nil {
		t.Fatal("expected help --bogus error")
	}
	if err := minApp.RunArgs(context.Background(), []string{"version", "extra"}); err == nil {
		t.Fatal("expected version extra arg error")
	}

	var gotStr, gotSubStr string
	var gotInt int
	var gotI64 int64
	var gotF64 float64
	var gotDur time.Duration
	var gotStrs []string
	var gotInts []int
	var gotDurs []time.Duration

	pApp := apprun.NewCLI(func(c *apprun.Cmd) func() error {
		_ = c.RegisterPersistentString("tenant", "T", "acme", "tenant")
		_ = c.RegisterPersistentInt("retries", "", 1, "retries")
		_ = c.RegisterPersistentInt64("max-bytes", "", 1024, "max bytes")
		_ = c.RegisterPersistentFloat64("threshold", "", 0.5, "threshold")
		_ = c.RegisterPersistentDuration("timeout", "", time.Second, "timeout")
		_ = c.RegisterPersistentStrings("labels", "", []string{"a"}, "labels")
		_ = c.RegisterPersistentInts("codes", "", []int{200}, "codes")
		_ = c.RegisterPersistentDurations("backoffs", "", []time.Duration{time.Millisecond}, "backoffs")
		c.AddSubCommand("run", "run task", func(sub *apprun.Cmd) func() error {
			return func() error {
				gotStr = sub.GetString("tenant")
				gotInt = sub.GetInt("retries")
				gotI64 = sub.GetInt64("max-bytes")
				gotF64 = sub.GetFloat64("threshold")
				gotDur = sub.GetDuration("timeout")
				gotStrs = sub.GetStrings("labels")
				gotInts = sub.GetInts("codes")
				gotDurs = sub.GetDurations("backoffs")
				gotSubStr = gotStr
				return nil
			}
		})
		return nil
	}, "pers", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)

	if err := pApp.RunArgs(context.Background(), []string{
		"run", "-T", "globex", "--retries", "3", "--max-bytes", "2048",
		"--threshold", "0.75", "--timeout", "2s", "--labels", "x,y",
		"--codes", "200,201", "--backoffs", "5ms,10ms",
	}); err != nil {
		t.Fatalf("persistent flags run failed: %v", err)
	}
	if gotSubStr != "globex" || gotInt != 3 || gotI64 != 2048 || gotF64 != 0.75 ||
		gotDur != 2*time.Second || !reflect.DeepEqual(gotStrs, []string{"x", "y"}) ||
		!reflect.DeepEqual(gotInts, []int{200, 201}) ||
		!reflect.DeepEqual(gotDurs, []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}) {
		t.Fatalf("unexpected persistent values")
	}

	// Persistent name/short collision in child must fail.
	collApp := apprun.NewCLI(func(c *apprun.Cmd) func() error {
		_ = c.RegisterPersistentString("tenant", "T", "acme", "tenant")
		c.AddSubCommand("child1", "", func(sub *apprun.Cmd) func() error {
			_ = sub.RegisterString("tenant", "", "", "dup")
			return nil
		})
		c.AddSubCommand("child2", "", func(sub *apprun.Cmd) func() error {
			_ = sub.RegisterString("other", "T", "", "dup short")
			return nil
		})
		return nil
	}, "coll", "", apprun.WithSignals())
	if err := collApp.RunArgs(context.Background(), []string{"child1"}); err == nil || !strings.Contains(err.Error(), "persistent flag") {
		t.Fatalf("expected persistent name collision error, got %v", err)
	}
	if err := collApp.RunArgs(context.Background(), []string{"child2"}); err == nil || !strings.Contains(err.Error(), "persistent flag") {
		t.Fatalf("expected persistent short collision error, got %v", err)
	}
}

func TestFlagOptionsDependenciesAndPluralParsing(t *testing.T) {
	var stdout, stderr bytes.Buffer

	newRuleApp := func() *apprun.App {
		stdout.Reset()
		stderr.Reset()
		return apprun.NewScript(func(c *apprun.Cmd) func() error {
			_ = c.RegisterString("api-key", "", "", "API token", apprun.Required())
			_ = c.RegisterString("mode", "", "fast", "sync mode",
				apprun.OneOf("fast", "strict"),
				apprun.RequiresWhen("strict", "confirm"),
			)
			_ = c.RegisterBool("confirm", "", false, "confirm strict mode")
			_ = c.RegisterBool("force", "f", false, "force write", apprun.ConflictsWith("dry"))
			_ = c.RegisterBool("dry", "", false, "extra dry flag")
			_ = c.RegisterInts("ports", "", nil, "service ports", apprun.RequiresWhen("443", "tls-cert"))
			_ = c.RegisterString("tls-cert", "", "", "TLS certificate path")
			_ = c.RegisterDurations("windows", "", nil, "retry windows", apprun.OneOf("1s", "5s"))
			_ = c.RegisterStrings("roles", "", nil, "roles", apprun.OneOf("admin", "viewer"))
			return func() error { return nil }
		}, "ruleapp", "rules demo",
			apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
			apprun.WithSignals(),
		)
	}

	// Required flag still allows help and --version, and help includes rule metadata.
	if err := newRuleApp().RunArgs(context.Background(), []string{"help"}); err != nil {
		t.Fatalf("help should bypass Required check: %v", err)
	}
	if !strings.Contains(stdout.String(), "required") || !strings.Contains(stdout.String(), "conflicts with --dry") {
		t.Fatalf("expected flag rule metadata in help, got:\n%s", stdout.String())
	}
	if err := newRuleApp().RunArgs(context.Background(), []string{"--version"}); err != nil {
		t.Fatalf("--version should bypass Required check: %v", err)
	}

	// Missing required flag, OneOf mismatch, RequiresWhen mismatch, ConflictsWith, and cluster extra value.
	cases := []struct {
		args    []string
		wantErr string
	}{
		{args: nil, wantErr: "missing required flag --api-key"},
		{args: []string{"--api-key", "k", "--mode", "bogus"}, wantErr: "invalid value"},
		{args: []string{"--api-key", "k", "--mode", "strict"}, wantErr: "--mode=strict requires --confirm"},
		{args: []string{"--api-key", "k", "--ports", "80", "443"}, wantErr: "--ports=443 requires --tls-cert"},
		{args: []string{"--api-key", "k", "--windows", "2s"}, wantErr: "invalid value"},
		{args: []string{"--api-key", "k", "--force", "--dry"}, wantErr: "cannot be used together"},
		{args: []string{"--api-key", "k", "--mode", "fast", "strict"}, wantErr: "accepts 1 value"},
		{args: []string{"--api-key", "k", "-vv", "extra"}, wantErr: "does not take a value"},
		{args: []string{"--api-key", "k", "--roles", "superuser"}, wantErr: "invalid value"},
	}
	for _, tc := range cases {
		err := newRuleApp().RunArgs(context.Background(), tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("args=%v: expected %q, got %v", tc.args, tc.wantErr, err)
		}
	}

	// Valid combination succeeds.
	if err := newRuleApp().RunArgs(context.Background(), []string{
		"--api-key", "secret",
		"--mode", "strict", "--confirm",
		"--ports", "80", "443", "--tls-cert", "/tmp/cert.pem",
		"--windows", "1s", "5s",
	}); err != nil {
		t.Fatalf("expected valid rules combination to pass, got %v", err)
	}

	// Empty-value branch in formatFlagValues with RequiresWhen("x") and WithNoDefaultFlags + empty-name help.
	noDefApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		_ = c.RegisterString("opt", "", "", "optional", apprun.RequiresWhen("go", "other"))
		_ = c.RegisterString("other", "", "", "other")
		c.AddSummary("nodef")
		return func() error { return nil }
	}, "nodef", "",
		apprun.WithNoDefaultFlags(),
		apprun.WithEnvPrefix(""),
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := noDefApp.RunArgs(context.Background(), []string{"help"}); err != nil {
		t.Fatal(err)
	}
	if err := noDefApp.RunArgs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestSummaryZeroSuppressionAndWarnErrorEmails(t *testing.T) {
	var stdout, stderr bytes.Buffer

	// Zero summary prints to stdout but does not send email unless --always-email-summary is passed.
	mailer := &mockMailer{}
	var customUpdated int64
	zeroApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		sum := c.AddSummary("cron-sync")
		sum.SetField("env", c.GetString("env"))
		sum.SetCounter("checked", 0)
		return func() error {
			return nil
		}
	}, "cron", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSummaryMailer(mailer),
		apprun.WithSignals(),
	)
	if err := zeroApp.RunArgs(context.Background(), []string{"--summary-email-to", "ops@example.com"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "=== cron-sync [ok]") {
		t.Fatalf("expected summary on stdout even when zero, got %q", stdout.String())
	}
	if len(mailer.emails) != 0 {
		t.Fatalf("expected zero summary not to send email, got %+v", mailer.emails)
	}

	// Non-empty line alone triggers defaultShouldEmail.
	lineApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		sum := c.AddSummary("cron-line")
		return func() error {
			sum.AddLine("synced records")
			return nil
		}
	}, "cronl", "", apprun.WithIO(strings.NewReader(""), &stdout, &stderr), apprun.WithSummaryMailer(mailer), apprun.WithSignals())
	if err := lineApp.RunArgs(context.Background(), []string{"--summary-email-to", "ops@example.com"}); err != nil {
		t.Fatal(err)
	}
	if len(mailer.emails) != 1 || !strings.Contains(mailer.emails[0].body, "synced records") {
		t.Fatalf("expected summary email when line added, got %+v", mailer.emails)
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		if !strings.Contains(mailer.emails[0].subject, "cron-line@"+host) || !strings.Contains(mailer.emails[0].body, "host: "+host+"\n") {
			t.Fatalf("expected host %q in email subject and body, got %+v", host, mailer.emails[0])
		}
	}

	// Empty hostname omits @host and host: prefix cleanly.
	noHostMailer := &mockMailer{}
	noHostApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		sum := c.AddSummary("cron-nohost")
		return func() error {
			sum.AddLine("synced")
			return nil
		}
	}, "cronnh", "", apprun.WithIO(strings.NewReader(""), &stdout, &stderr), apprun.WithSummaryMailer(noHostMailer), apprun.WithHostname(func() (string, error) {
		return "", errors.New("unavailable")
	}), apprun.WithSignals())
	if err := noHostApp.RunArgs(context.Background(), []string{"--summary-email-to", "ops@example.com"}); err != nil {
		t.Fatal(err)
	}
	if len(noHostMailer.emails) != 1 || strings.Contains(noHostMailer.emails[0].subject, "@") || strings.Contains(noHostMailer.emails[0].body, "host: ") {
		t.Fatalf("expected no host tag when hostname empty, got %+v", noHostMailer.emails)
	}

	// Released version appears in summary header.
	stdout.Reset()
	verApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		c.AddSummary("gofig")
		return func() error { return nil }
	}, "gofig", "", apprun.WithVersion("v0.10.3"), apprun.WithIO(strings.NewReader(""), &stdout, &stderr), apprun.WithSignals())
	if err := verApp.RunArgs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "=== gofig v0.10.3 [ok]") {
		t.Fatalf("expected version in summary header, got %q", stdout.String())
	}

	// Custom SetShouldEmail allows non-work counters (like fetched=5, updated=0) to suppress email.
	stdout.Reset()
	mailer.emails = nil
	customApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		sum := c.AddSummary("cron-custom")
		sum.SetShouldEmail(func(snap apprun.SummarySnapshot) bool {
			return snap.Counters["updated"] > 0 || snap.Error != ""
		})
		return func() error {
			sum.SetCounter("fetched", 5)
			sum.SetCounter("updated", customUpdated)
			return nil
		}
	}, "cronc", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSummaryMailer(mailer),
		apprun.WithSignals(),
	)
	if err := customApp.RunArgs(context.Background(), []string{"--summary-email-to", "ops@example.com"}); err != nil {
		t.Fatal(err)
	}
	if len(mailer.emails) != 0 {
		t.Fatalf("expected custom zero heuristic to suppress email, got %+v", mailer.emails)
	}
	customUpdated = 2
	if err := customApp.RunArgs(context.Background(), []string{"--summary-email-to", "ops@example.com"}); err != nil {
		t.Fatal(err)
	}
	if len(mailer.emails) != 1 || !strings.Contains(mailer.emails[0].body, "updated: 2") {
		t.Fatalf("expected custom heuristic to email when updated=2, got %+v", mailer.emails)
	}

	// Registration order of Defer vs AddSummary: defers always log/run before summary flush.
	var combinedOut bytes.Buffer
	orderApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		c.Defer(func() {
			slog.Info("final cleanup log")
		})
		// AddSummary called AFTER Defer, and writes to the same buffer to verify ordering.
		c.AddSummary("ordered")
		return func() error { return nil }
	}, "orderapp", "",
		apprun.WithIO(strings.NewReader(""), &combinedOut, &combinedOut),
		apprun.WithSignals(),
	)
	if err := orderApp.RunArgs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	logIdx := strings.Index(combinedOut.String(), "final cleanup log")
	sumIdx := strings.Index(combinedOut.String(), "=== ordered [ok]")
	if logIdx < 0 || sumIdx < 0 || sumIdx < logIdx {
		t.Fatalf("expected cleanup log before summary flush regardless of Defer/AddSummary order, got:\n%s", combinedOut.String())
	}

	// Error and warning emails with AddSummary -> [failed] summary printed on stdout too.
	stdout.Reset()
	stderr.Reset()
	mailer.emails = nil
	failedSumApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		c.AddSummary("job")
		return func() error { return errors.New("sync error") }
	}, "fjob", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	)
	if err := failedSumApp.RunArgs(context.Background(), nil); err == nil || !strings.Contains(stdout.String(), "[failed]") {
		t.Fatalf("expected [failed] summary, got err=%v out=%q", err, stdout.String())
	}

	// Error and warning emails without AddSummary, plus WithAttrs/WithGroup + -q stderr suppression.
	stdout.Reset()
	stderr.Reset()
	mailer.emails = nil
	diagApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		return func() error {
			c.AddWarning("")
			c.AddWarningf("disk usage %d%%", 85)
			c.AddError(nil)
			c.AddError(errors.New("cache miss"))
			slog.With("svc", "sync").WithGroup("req").Warn("slow upstream", "ms", 900)
			slog.Error("")
			slog.Error("write failed", "id", 42)
			return errors.New("returned up stack")
		}
	}, "diagapp", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSummaryMailer(mailer),
		apprun.WithSignals(),
	)
	err := diagApp.RunArgs(context.Background(), []string{
		"-q",
		"--error-email-to", "err@example.com",
		"--warn-email-to", "warn@example.com",
	})
	if err == nil || !strings.Contains(err.Error(), "returned up stack") {
		t.Fatalf("expected returned error, got %v", err)
	}
	if strings.Contains(stderr.String(), "slow upstream") {
		t.Fatalf("expected -q to suppress warning log on stderr, got %q", stderr.String())
	}
	if len(mailer.emails) != 2 {
		t.Fatalf("expected error + warn emails, got %+v", mailer.emails)
	}
	if !strings.Contains(mailer.emails[0].body, "cache miss") || !strings.Contains(mailer.emails[0].body, "write failed id=42") || !strings.Contains(mailer.emails[0].body, "returned up stack") {
		t.Fatalf("unexpected error email body:\n%s", mailer.emails[0].body)
	}
	if !strings.Contains(mailer.emails[1].body, "disk usage 85%") || !strings.Contains(mailer.emails[1].body, "slow upstream ms=900") {
		t.Fatalf("unexpected warn email body:\n%s", mailer.emails[1].body)
	}

	// Returned empty-message error does not add blank entry.
	mailer.emails = nil
	_ = apprun.NewScript(func(c *apprun.Cmd) func() error {
		return func() error { return errors.New(" ") }
	}, "emptyerr", "",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSummaryMailer(mailer),
		apprun.WithSignals(),
	).RunArgs(context.Background(), []string{"--error-email-to", "err@example.com"})
	if len(mailer.emails) != 0 {
		t.Fatalf("expected blank error not to trigger error email, got %+v", mailer.emails)
	}

	// Mailer delivery failures on error-email-to and warn-email-to propagate errors.
	failErrMailer := &errMailer{err: errors.New("smtp error delivery")}
	errApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		return func() error {
			c.AddError(errors.New("job boom"))
			return nil
		}
	}, "em", "", apprun.WithSummaryMailer(failErrMailer), apprun.WithSignals())
	if got := errApp.RunArgs(context.Background(), []string{"--error-email-to", "err@example.com"}); got == nil || !strings.Contains(got.Error(), "smtp error delivery") {
		t.Fatalf("expected error-email delivery failure, got %v", got)
	}

	warnApp := apprun.NewScript(func(c *apprun.Cmd) func() error {
		return func() error {
			c.AddWarning("warn boom")
			return nil
		}
	}, "wm", "", apprun.WithSummaryMailer(failErrMailer), apprun.WithSignals())
	if got := warnApp.RunArgs(context.Background(), []string{"--warn-email-to", "warn@example.com"}); got == nil || !strings.Contains(got.Error(), "smtp error delivery") {
		t.Fatalf("expected warn-email delivery failure, got %v", got)
	}
}

func TestFindConfig(t *testing.T) {
	emptyDir := t.TempDir()
	if got := apprun.FindConfig("apprun-test", "smtp_config.json", emptyDir); got != "" {
		t.Fatalf("expected empty path, got %q", got)
	}
	if got := apprun.FindConfig("apprun-test", "smtp_config.json"); got != "" {
		t.Logf("found existing config on host: %q", got)
	}

	cfgDir := t.TempDir()
	// Directory with the same name as filename should be skipped.
	if err := os.Mkdir(filepath.Join(emptyDir, "smtp_config.json"), 0750); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "smtp_config.json")
	if err := os.WriteFile(cfgPath, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := apprun.FindConfig("apprun-test", "smtp_config.json", emptyDir, cfgDir); got != cfgPath {
		t.Fatalf("expected %q, got %q", cfgPath, got)
	}

	// Binary directory is searched first, before working dir and extra dirs.
	binDir := t.TempDir()
	binCfg := filepath.Join(binDir, "smtp_config.json")
	if err := os.WriteFile(binCfg, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	cwdDir := t.TempDir()
	cwdCfg := filepath.Join(cwdDir, "smtp_config.json")
	if err := os.WriteFile(cwdCfg, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwdDir)

	restoreExe := apprun.SetExecutablePathForTest(func() (string, error) {
		return filepath.Join(binDir, "apprun-test"), nil
	})
	if got := apprun.FindConfig("apprun-test", "smtp_config.json", emptyDir, cfgDir); got != binCfg {
		restoreExe()
		t.Fatalf("expected binary dir config %q first, got %q", binCfg, got)
	}
	// Duplicate / empty dirs work cleanly.
	if got := apprun.FindConfig("", "smtp_config.json", "", binDir, binDir); got != binCfg {
		restoreExe()
		t.Fatalf("expected %q, got %q", binCfg, got)
	}
	restoreExe()

	restoreErr := apprun.SetExecutablePathForTest(func() (string, error) {
		return "", errors.New("no executable")
	})
	// When binary dir lookup fails, working directory "." wins before extra dirs.
	if got := apprun.FindConfig("apprun-test", "smtp_config.json", emptyDir, cfgDir); got != "smtp_config.json" {
		restoreErr()
		t.Fatalf("expected working dir smtp_config.json, got %q", got)
	}
	restoreErr()
}

func TestNewSMTPMailerFromConfig(t *testing.T) {
	emptyDir := t.TempDir()
	if m := apprun.NewSMTPMailerFromConfig("apprun-test", emptyDir); m != nil {
		t.Fatal("expected nil mailer when no config or env is set")
	}

	// Bad JSON logs a warning and returns nil when env is empty.
	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "smtp_config.json"), []byte("{bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if m := apprun.NewSMTPMailerFromConfigWithEnvForTest("apprun-test", nil, badDir); m != nil {
		t.Fatal("expected nil mailer on invalid JSON with empty env")
	}

	// Valid smtp_config.json plus env override builds non-nil mailer.
	cfgDir := t.TempDir()
	cfgJSON := `{"smtp_host":"smtp.example.com","smtp_port":587,"smtp_from":"bot@example.com","smtp_to":"ops@example.com","smtp_user":"u","smtp_password":"p","smtp_tls":true}`
	if err := os.WriteFile(filepath.Join(cfgDir, "smtp_config.json"), []byte(cfgJSON), 0600); err != nil {
		t.Fatal(err)
	}
	if m := apprun.NewSMTPMailerFromConfig("apprun-test", emptyDir, cfgDir); m == nil {
		t.Fatal("expected non-nil mailer from smtp_config.json")
	}
	env := map[string]string{"MYAPP_SMTP_TO": "oncall@example.com"}
	if m := apprun.NewSMTPMailerFromConfigWithEnvForTest("myapp", env, cfgDir); m == nil {
		t.Fatal("expected non-nil mailer with env override")
	}
}

type bufWriteCloser struct {
	bytes.Buffer
	closed bool
}

func (b *bufWriteCloser) Close() error {
	b.closed = true
	return nil
}

func TestLogOutputDestinations(t *testing.T) {
	// stdout destination
	var stdout, stderr bytes.Buffer
	appOut := apprun.NewScript(func(*apprun.Cmd) func() error {
		return func() error {
			slog.Info("hello-stdout")
			return nil
		}
	}, "logtest", "", apprun.WithIO(strings.NewReader(""), &stdout, &stderr), apprun.WithSignals())
	if err := appOut.RunArgs(context.Background(), []string{"--log-output", "stdout"}); err != nil {
		t.Fatalf("stdout log-output: %v", err)
	}
	if !strings.Contains(stdout.String(), "hello-stdout") || stderr.Len() != 0 {
		t.Fatalf("unexpected stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	// syslog destination with custom opener + error propagation
	sysBuf := &bufWriteCloser{}
	var gotTag string
	appSys := apprun.NewScript(func(*apprun.Cmd) func() error {
		return func() error {
			slog.Info("hello-syslog")
			return nil
		}
	}, "mytag", "", apprun.WithSyslogOpener(func(tag string) (io.WriteCloser, error) {
		gotTag = tag
		return sysBuf, nil
	}), apprun.WithSignals())
	if err := appSys.RunArgs(context.Background(), []string{"--log-output", "syslog"}); err != nil {
		t.Fatalf("syslog log-output: %v", err)
	}
	if gotTag != "mytag" || !sysBuf.closed || !strings.Contains(sysBuf.String(), "hello-syslog") {
		t.Fatalf("unexpected syslog state: tag=%q closed=%v body=%q", gotTag, sysBuf.closed, sysBuf.String())
	}

	appSysErr := apprun.NewScript(func(*apprun.Cmd) func() error { return func() error { return nil } }, "mytag", "",
		apprun.WithSyslogOpener(func(string) (io.WriteCloser, error) { return nil, errors.New("no syslog") }),
		apprun.WithSignals())
	if err := appSysErr.RunArgs(context.Background(), []string{"--log-output", "syslog"}); err == nil {
		t.Fatal("expected syslog open error")
	}

	// file destination + open error
	logFile := filepath.Join(t.TempDir(), "app.log")
	appFile := apprun.NewScript(func(*apprun.Cmd) func() error {
		return func() error {
			slog.Info("hello-file")
			return nil
		}
	}, "filetag", "", apprun.WithSignals())
	if err := appFile.RunArgs(context.Background(), []string{"--log-output", "file:" + logFile}); err != nil {
		t.Fatalf("file log-output: %v", err)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil || !strings.Contains(string(raw), "hello-file") {
		t.Fatalf("unexpected log file: raw=%q err=%v", raw, err)
	}
	if err := appFile.RunArgs(context.Background(), []string{"--log-output", "/dev/null/bad.log"}); err == nil {
		t.Fatal("expected log file open error")
	}

	// Default openSyslog path (best-effort call; succeeds on macOS/Linux with syslogd or returns error).
	appRealSys := apprun.NewScript(func(*apprun.Cmd) func() error { return func() error { return nil } }, "mytag", "", apprun.WithSignals())
	_ = appRealSys.RunArgs(context.Background(), []string{"--log-output", "syslog"})

	// Cover log closer error and help tabwriter flush error.
	badWC := failWriteCloser{}
	appCloseErr := apprun.NewScript(func(*apprun.Cmd) func() error { return func() error { return nil } }, "mytag", "",
		apprun.WithSyslogOpener(func(string) (io.WriteCloser, error) { return badWC, nil }),
		apprun.WithSignals())
	if err := appCloseErr.RunArgs(context.Background(), []string{"--log-output", "syslog"}); err != nil {
		t.Fatalf("unexpected syslog close test error: %v", err)
	}
	appHelpErr := apprun.NewCLI(func(*apprun.Cmd) func() error { return nil }, "mycli", "desc",
		apprun.WithIO(nil, badWC, badWC),
		apprun.WithSignals())
	if err := appHelpErr.RunArgs(context.Background(), []string{"help"}); err != nil {
		t.Fatalf("unexpected help test error: %v", err)
	}
}

type failWriteCloser struct{}

func (failWriteCloser) Write([]byte) (int, error) { return 0, errors.New("write err") }
func (failWriteCloser) Close() error              { return errors.New("close err") }
