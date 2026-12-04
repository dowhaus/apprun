package apprun_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	var gotGlobal bool

	app := apprun.NewScript("myapp",
		apprun.WithConfig(cfg),
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithGlobalBool("update", "u", false, "global update toggle"),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		envFlag := c.RegisterString("env", "e", "dev", "environment")
		workers := c.RegisterInt("workers", "w", 2, "worker count")
		big := c.RegisterInt64("big", "", 100, "int64 flag")
		ratio := c.RegisterFloat64("ratio", "", 1.0, "float64 flag")
		timeout := c.RegisterDuration("timeout", "t", 5*time.Second, "timeout")
		tags := c.RegisterStrings("tags", "", nil, "tags")
		ports := c.RegisterInts("ports", "", []int{80}, "ports")
		sleeps := c.RegisterDurations("sleeps", "", []time.Duration{time.Second}, "sleeps")

		return func() error {
			gotEnv = envFlag
			gotFromGet = c.GetString("env")
			gotWorkers = workers
			gotBig = big
			gotRatio = ratio
			gotTimeout = timeout
			gotTags = tags
			gotPorts = ports
			gotSleeps = sleeps
			gotGlobal = c.GetBool("update")
			return nil
		}
	})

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
	if !gotGlobal {
		t.Fatal("expected global -u / update flag to be true")
	}
}

func TestRejectsUnknownFlagArgBoundsAndGlobalCollision(t *testing.T) {
	var stdout, stderr bytes.Buffer
	ranClosure := false

	app := apprun.NewCLI("mycli",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		_ = c.RegisterString("name", "n", "world", "name")
		c.NoArgs()
		return func() error {
			ranClosure = true
			return nil
		}
	})

	err := app.RunArgs(context.Background(), []string{"--bogus"})
	if err == nil || !strings.Contains(err.Error(), "unknown flag: --bogus") {
		t.Fatalf("expected unknown flag error, got %v", err)
	}
	if ranClosure {
		t.Fatal("closure must not run when unknown flag is present")
	}

	err = app.RunArgs(context.Background(), []string{"unexpected-positional"})
	if err == nil || !strings.Contains(err.Error(), "expected at most 0 argument") {
		t.Fatalf("expected NoArgs error, got %v", err)
	}

	// Global flag collision check.
	app2 := apprun.NewCLI("mycli",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		_ = c.RegisterBool("verbose", "v", false, "duplicate global")
		return func() error { return nil }
	})
	if err := app2.RunArgs(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "global flag") {
		t.Fatalf("expected global flag conflict error, got %v", err)
	}
}

func TestSubcommandsHelpVersionAndArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var ranSub string

	buildApp := func() *apprun.App {
		stdout.Reset()
		stderr.Reset()
		return apprun.NewCLI("gofig",
			apprun.WithVersion("1.2.3"),
			apprun.WithDescription("declarative host config"),
			apprun.WithEnvPrefix("GOFIG"),
			apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
			apprun.WithSignals(),
		).AddScript(func(c *apprun.Cmd) func() error {
			_ = c.RegisterBool("dry-run", "n", false, "dry run")
			c.RegisterCommand("plan", "show planned drift", func(sub *apprun.Cmd) func() error {
				detail := sub.RegisterBool("detail", "d", false, "include diff")
				sub.MaxArgs(1)
				return func() error {
					if detail {
						ranSub = "plan:detail:" + sub.Arg(0)
					} else {
						ranSub = "plan"
					}
					return nil
				}
			})
			return nil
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

	if err := buildApp().RunArgs(context.Background(), []string{"help", "plan"}); err != nil {
		t.Fatal(err)
	}
	helpOut := stdout.String()
	if !strings.Contains(helpOut, "--detail") || !strings.Contains(helpOut, "--dry-run") || !strings.Contains(helpOut, "--log-level") {
		t.Fatalf("help output missing expected flags:\n%s", helpOut)
	}

	if err := buildApp().RunArgs(context.Background(), []string{"plan", "--detail", "host-1"}); err != nil {
		t.Fatal(err)
	}
	if ranSub != "plan:detail:host-1" {
		t.Fatalf("expected plan:detail:host-1, got %q", ranSub)
	}

	if err := buildApp().RunArgs(context.Background(), []string{"nonexistent"}); err == nil {
		t.Fatal("expected error for unknown subcommand")
	}
}

func TestDeferOrderPanicRecoveryAndSummaryFlush(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var order []string

	app := apprun.NewScript("worker",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		sum := c.AddSummary("sync job")
		c.Defer(func() { order = append(order, "first") })
		c.DeferErr(func() error {
			order = append(order, "second")
			return nil
		})
		return func() error {
			c.Logger().Debug("debug log")
			c.Logger().Info("working")
			var wg sync.WaitGroup
			for i := 0; i < 4; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					sum.Inc("items")
				}()
			}
			wg.Wait()
			sum.AddLinef("processed %d items", 4)
			sum.AddError(errors.New("partial warn"))
			panic("boom")
		}
	})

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

type mockMailer struct {
	subject string
	body    string
	to      string
}

func (m *mockMailer) SendSummary(subject, body, toOverride string) error {
	m.subject = subject
	m.body = body
	m.to = toOverride
	return nil
}

func TestPipedStdinAndSummaryMailer(t *testing.T) {
	var stdout, stderr bytes.Buffer
	mailer := &mockMailer{}

	app := apprun.NewScript("piper",
		apprun.WithIO(strings.NewReader("alpha\nbeta\n"), &stdout, &stderr),
		apprun.WithSummaryMailer(mailer),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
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
	})

	err := app.RunArgs(context.Background(), []string{"--summary-to", "both", "--summary-email", "ops@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "lines: 2") {
		t.Fatalf("expected summary on stdout, got %q", stdout.String())
	}
	if mailer.to != "ops@example.com" || !strings.Contains(mailer.body, "lines: 2") {
		t.Fatalf("unexpected mailer payload: %+v", mailer)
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

	app := apprun.NewServer("srv",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithShutdownTimeout(2*time.Second),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		sum := c.AddSummary("server")
		c.Defer(func() { cleaned = true })
		return func() error {
			close(started)
			<-c.Context().Done()
			sum.SetField("shutdown", "graceful")
			return nil
		}
	})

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

func TestGlobalOptionsArgBoundsDoubleDashAndExitCode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var gotRegion string
	var gotRetries int
	var gotWait time.Duration
	var gotBytes string
	var gotArgs []string

	app := apprun.NewCLI("tools",
		apprun.WithGlobalString("region", "", "us-east", "global region"),
		apprun.WithGlobalInt("retries", "", 3, "global retries"),
		apprun.WithGlobalDuration("wait", "", time.Second, "global wait"),
		apprun.WithIO(strings.NewReader("raw-bytes"), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		c.AddSummary("tools")
		c.RegisterCommand("work", "do work", func(sub *apprun.Cmd) func() error {
			sub.MinArgs(1)
			return func() error {
				gotRegion = sub.GetString("region")
				gotRetries = sub.GetInt("retries")
				gotWait = sub.GetDuration("wait")
				b, err := sub.ReadStdinBytes()
				if err != nil {
					return err
				}
				gotBytes = string(b)
				gotArgs = sub.Args()
				sub.Summary().SetCounter("args", int64(len(gotArgs)))
				return nil
			}
		})
		return nil
	})

	err := app.RunArgs(context.Background(), []string{
		"--region", "eu-west",
		"--retries=5",
		"--wait", "2s",
		"work",
		"--",
		"--not-a-flag",
	})
	if err != nil {
		t.Fatalf("RunArgs failed: %v", err)
	}
	if gotRegion != "eu-west" || gotRetries != 5 || gotWait != 2*time.Second || gotBytes != "raw-bytes" {
		t.Fatalf("unexpected values: region=%q retries=%d wait=%v bytes=%q", gotRegion, gotRetries, gotWait, gotBytes)
	}
	if !reflect.DeepEqual(gotArgs, []string{"--not-a-flag"}) {
		t.Fatalf("expected [--not-a-flag], got %v", gotArgs)
	}

	// Verify MinArgs & ExactArgs failure.
	if err := app.RunArgs(context.Background(), []string{"work"}); err == nil {
		t.Fatal("expected MinArgs error")
	}

	exactApp := apprun.NewScript("exact",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		c.ExactArgs(2)
		return func() error { return apprun.NewExitError(7, errors.New("custom exit")) }
	})
	if err := exactApp.RunArgs(context.Background(), []string{"only-one"}); err == nil {
		t.Fatal("expected ExactArgs error")
	}
	err = exactApp.RunArgs(context.Background(), []string{"one", "two"})
	if apprun.ExitCode(err) != 7 {
		t.Fatalf("expected exit code 7, got %d (%v)", apprun.ExitCode(err), err)
	}
}

func TestRunMainWithArgsExitAndOSArgs(t *testing.T) {
	var stdout, stderr bytes.Buffer
	exitCode := -1

	app := apprun.NewScript("demo",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithArgs("--version"),
		apprun.WithVersion("2.0.0"),
		apprun.WithExit(func(code int) { exitCode = code }),
		apprun.WithSignals(),
	).AddCommand(func(c *apprun.Cmd) func() error {
		return func() error { return nil }
	})
	app.RunMain()
	if exitCode != -1 || strings.TrimSpace(stdout.String()) != "demo 2.0.0" {
		t.Fatalf("unexpected RunMain success: exit=%d out=%q", exitCode, stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	exitCode = -1
	failApp := apprun.NewScript("demo",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithArgs(),
		apprun.WithExit(func(code int) { exitCode = code }),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		return func() error { return apprun.NewExitError(5, nil) }
	})
	failApp.RunMain()
	if exitCode != 5 || !strings.Contains(stderr.String(), "exit status 5") {
		t.Fatalf("unexpected RunMain failure: exit=%d err=%q", exitCode, stderr.String())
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
	sigApp := apprun.NewScript("sig",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
	).AddScript(func(c *apprun.Cmd) func() error {
		return func() error { return nil }
	})
	if err := sigApp.RunArgs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	// Test Run() reading os.Args and empty app name fallback.
	origArgs := os.Args
	t.Cleanup(func() { os.Args = origArgs })

	os.Args = []string{"/tmp/mybin", "--version"}
	stdout.Reset()
	osApp := apprun.NewScript("",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		return func() error { return nil }
	})
	if err := osApp.Run(); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(stdout.String()) != "mybin dev" {
		t.Fatalf("expected mybin dev, got %q", stdout.String())
	}

	os.Args = []string{"/tmp/mybin"}
	if err := osApp.Run(); err != nil {
		t.Fatal(err)
	}

	// Missing root command and nil parent context.
	noRoot := apprun.NewScript("empty", apprun.WithSignals())
	if err := noRoot.RunArgs(nil, nil); err == nil {
		t.Fatal("expected error with no root command")
	}
	if err := osApp.RunArgs(nil, nil); err != nil {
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
	var gotOOB string

	app := apprun.NewScript("dotapp",
		apprun.WithAutoDotEnv(true),
		apprun.WithIO(strings.NewReader("in"), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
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
			gotOOB = c.Arg(-1)
			c.Logger().Warn("warn msg")
			c.Logger().Error("err msg")
			return nil
		}
	})

	if err := app.RunArgs(context.Background(), []string{"--log-level", "warn"}); err != nil {
		t.Fatal(err)
	}
	if gotMsg != "hello-dotenv" || gotI64 != 42 || gotF64 != 1.5 || gotOOB != "" ||
		!reflect.DeepEqual(gotStrs, []string{"x"}) ||
		!reflect.DeepEqual(gotInts, []int{1}) ||
		!reflect.DeepEqual(gotDurs, []time.Duration{time.Second}) {
		t.Fatalf("unexpected getters: msg=%q i64=%d f64=%v strs=%v ints=%v durs=%v oob=%q",
			gotMsg, gotI64, gotF64, gotStrs, gotInts, gotDurs, gotOOB)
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
	pipeApp := apprun.NewScript("pipe",
		apprun.WithIO(pr, &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		return func() error {
			pipedOpen = c.HasPipedStdin()
			_ = pr.Close()
			pipedClosed = c.HasPipedStdin()
			return nil
		}
	})
	if err := pipeApp.RunArgs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !pipedOpen || pipedClosed {
		t.Fatalf("expected pipedOpen=true pipedClosed=false, got %v %v", pipedOpen, pipedClosed)
	}
}

func TestFlagParsingClustersErrorsAndCollisions(t *testing.T) {
	var stdout, stderr bytes.Buffer

	// Test bool=false, float64 CLI flag, short -s=val, short cluster -vv, and Args() with unconsumed flag.
	var gotBool bool
	var gotFloat float64
	var gotShort string
	var gotArgs []string
	app := apprun.NewScript("flags",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		gotBool = c.RegisterBool("flag", "f", true, "bool flag")
		gotFloat = c.RegisterFloat64("rate", "r", 0, "float flag")
		gotShort = c.RegisterString("short", "s", "", "short flag")
		gotArgs = c.Args()
		return func() error { return nil }
	})
	if err := app.RunArgs(context.Background(), []string{"-f=false", "--rate", "3.25", "-s=ok", "-vf", "pos1"}); err != nil {
		t.Fatal(err)
	}
	if !gotBool || gotFloat != 3.25 || gotShort != "ok" || !reflect.DeepEqual(gotArgs, []string{"pos1"}) {
		t.Fatalf("unexpected flag parse: bool=%v float=%v short=%q args=%v", gotBool, gotFloat, gotShort, gotArgs)
	}
	if err := app.RunArgs(context.Background(), []string{"--flag=false", "-vv", "pos1"}); err != nil {
		t.Fatal(err)
	}
	if gotBool {
		t.Fatalf("expected gotBool=false")
	}
	// Trigger remainingPositionals skipping an unconsumed flag before "--".
	if err := app.RunArgs(context.Background(), []string{"--unknown", "pos1"}); err == nil {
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
		badApp := apprun.NewScript("bad",
			apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
			apprun.WithSignals(),
		).AddScript(func(c *apprun.Cmd) func() error {
			_ = c.RegisterBool("flag", "f", false, "")
			_ = c.RegisterFloat64("rate", "r", 0, "")
			_ = c.RegisterString("short", "s", "", "")
			_ = c.RegisterInt("count", "", 0, "")
			_ = c.RegisterInts("ints", "", nil, "")
			_ = c.RegisterDurations("durs", "", nil, "")
			return func() error { return nil }
		})
		if err := badApp.RunArgs(context.Background(), args); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}

	// Invalid config value for typed lookup.
	cfg := appconf.New()
	cfg.SetDefault("count", 1)
	cfg.Set("count", "not-an-int", appconf.SourceFile)
	cfgApp := apprun.NewScript("cfgerr",
		apprun.WithConfig(cfg),
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		_ = c.RegisterInt("count", "", 1, "")
		return func() error { return nil }
	})
	if err := cfgApp.RunArgs(context.Background(), nil); err == nil {
		t.Fatal("expected config lookup error")
	}

	// Config precedence excluding SourceDefault hits lookupOrDefault !ok fallback.
	noDefCfg := appconf.New(appconf.WithPrecedence(appconf.SourceFlag))
	noDefApp := apprun.NewScript("nodef",
		apprun.WithConfig(noDefCfg),
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		v := c.RegisterString("item", "", "fallback", "item")
		return func() error {
			if v != "fallback" {
				return errors.New("expected fallback")
			}
			return nil
		}
	})
	if err := noDefApp.RunArgs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	// Global flag registration collision via WithGlobalString.
	globalConflict := apprun.NewScript("gc",
		apprun.WithGlobalString("help", "", "", "dup"),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error { return nil })
	if err := globalConflict.RunArgs(context.Background(), nil); err == nil {
		t.Fatal("expected global flag collision error")
	}

	// Registration validation errors: empty name, multi-char short, short conflict with global,
	// duplicate long name, duplicate short name.
	regCases := []func(c *apprun.Cmd){
		func(c *apprun.Cmd) { _ = c.RegisterString("", "", "", "") },
		func(c *apprun.Cmd) { _ = c.RegisterString("foo", "ab", "", "") },
		func(c *apprun.Cmd) { _ = c.RegisterBool("myhelp", "h", false, "") },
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
		rApp := apprun.NewScript("reg", apprun.WithSignals()).AddScript(func(c *apprun.Cmd) func() error {
			fn(c)
			return func() error { return nil }
		})
		if err := rApp.RunArgs(context.Background(), nil); err == nil {
			t.Fatalf("case %d: expected flag registration error", i)
		}
	}

	// Negative arg bounds clamp to 0.
	boundsApp := apprun.NewScript("bounds", apprun.WithSignals()).AddScript(func(c *apprun.Cmd) func() error {
		c.ExactArgs(-1)
		c.MinArgs(-1)
		c.MaxArgs(-1)
		return func() error { return nil }
	})
	if err := boundsApp.RunArgs(context.Background(), []string{"extra"}); err == nil {
		t.Fatal("expected MaxArgs(0) error")
	}
}

func TestSubcommandsHelpInheritedFlagsAndDoubleDash(t *testing.T) {
	var stdout, stderr bytes.Buffer
	var rootArgs []string

	makeCLI := func() *apprun.App {
		stdout.Reset()
		stderr.Reset()
		return apprun.NewCLI("cli",
			apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
			apprun.WithSignals(),
		).AddScript(func(c *apprun.Cmd) func() error {
			c.AddSummary("cli")
			_ = c.RegisterBool("root-flag", "r", true, "root non-zero flag")
			c.RegisterCommand("group", "group cmd", func(g *apprun.Cmd) func() error {
				g.RegisterCommand("leaf", "leaf cmd", func(l *apprun.Cmd) func() error {
					_ = l.RegisterString("leaf-opt", "", "abc", "leaf opt")
					_ = l.RegisterStrings("leaf-tags", "", nil, "leaf tags")
					return func() error { return nil }
				})
				return nil
			})
			c.RegisterCommand("bad", "bad cmd", func(b *apprun.Cmd) func() error {
				_ = b.RegisterString("", "", "", "")
				return nil
			})
			return func() error {
				rootArgs = c.Args()
				return nil
			}
		})
	}

	// 3-level hierarchy: group has no local flags, leaf should still print Inherited Flags from root.
	if err := makeCLI().RunArgs(context.Background(), []string{"help", "group", "leaf"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "Inherited Flags:") || !strings.Contains(stdout.String(), "--root-flag") {
		t.Fatalf("expected Inherited Flags in leaf help, got:\n%s", stdout.String())
	}

	// Root help via "help" subcommand, "--help", and invoking group with no subcommand.
	if err := makeCLI().RunArgs(context.Background(), []string{"help"}); err != nil {
		t.Fatal(err)
	}
	if err := makeCLI().RunArgs(context.Background(), []string{"--help"}); err != nil {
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

	// Unknown help topic and broken subcommand in help/run.
	if err := makeCLI().RunArgs(context.Background(), []string{"help", "nope"}); err == nil {
		t.Fatal("expected unknown help topic error")
	}
	if err := makeCLI().RunArgs(context.Background(), []string{"help", "bad"}); err == nil {
		t.Fatal("expected subcommand registration error in help")
	}
	if err := makeCLI().RunArgs(context.Background(), []string{"bad"}); err == nil {
		t.Fatal("expected subcommand registration error in run")
	}

	// "--" prevents dispatching help/version/subcommands as commands.
	if err := makeCLI().RunArgs(context.Background(), []string{"--", "help", "version", "group"}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rootArgs, []string{"help", "version", "group"}) {
		t.Fatalf("expected positional args after --, got %v", rootArgs)
	}

	// Nil closure with no subcommands succeeds.
	nilClosureApp := apprun.NewScript("nilc",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error { return nil })
	if err := nilClosureApp.RunArgs(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	// RegisterCommand validation errors.
	cmdErrCases := []func(c *apprun.Cmd){
		func(c *apprun.Cmd) { c.RegisterCommand("  ", "", func(*apprun.Cmd) func() error { return nil }) },
		func(c *apprun.Cmd) { c.RegisterCommand("nilfn", "", nil) },
		func(c *apprun.Cmd) { c.RegisterCommand("help", "", func(*apprun.Cmd) func() error { return nil }) },
		func(c *apprun.Cmd) { c.RegisterCommand("version", "", func(*apprun.Cmd) func() error { return nil }) },
		func(c *apprun.Cmd) {
			c.RegisterCommand("dup", "", func(*apprun.Cmd) func() error { return nil })
			c.RegisterCommand("dup", "", func(*apprun.Cmd) func() error { return nil })
		},
	}
	for i, fn := range cmdErrCases {
		app := apprun.NewCLI("cmderr", apprun.WithSignals()).AddScript(func(c *apprun.Cmd) func() error {
			fn(c)
			return nil
		})
		if err := app.RunArgs(context.Background(), nil); err == nil {
			t.Fatalf("case %d: expected RegisterCommand error", i)
		}
	}
}

func TestDeferSummaryEdgesAndServerLifecycle(t *testing.T) {
	var stdout, stderr bytes.Buffer

	// Defer(nil), DeferErr(nil), panic in defer, DeferErr error, and AddSummary idempotency.
	app := apprun.NewScript("defers",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		s1 := c.AddSummary("")
		s2 := c.AddSummary("ignored")
		if s1 != s2 {
			t.Fatal("expected AddSummary to return existing Summary")
		}
		s1.AddError(nil)
		s1.AddError(errors.New("nonfatal"))
		s1.AddLine("summary note")
		s1.SetCounter("c", 7)
		s1.SetField("k", "v")
		c.Defer(nil)
		c.DeferErr(nil)
		c.Defer(func() { panic("defer boom") })
		c.DeferErr(func() error { return errors.New("cleanup err") })
		return func() error { return nil }
	})
	err := app.RunArgs(context.Background(), []string{"--summary-to", ""})
	if err == nil || !strings.Contains(err.Error(), "cleanup err") {
		t.Fatalf("expected cleanup err, got %v", err)
	}
	if !strings.Contains(stdout.String(), "=== defers [ok]") ||
		!strings.Contains(stdout.String(), "c: 7") ||
		!strings.Contains(stdout.String(), "summary note") ||
		!strings.Contains(stdout.String(), "item_error: nonfatal") {
		t.Fatalf("unexpected summary text:\n%s", stdout.String())
	}

	// Solo panic in defer sets firstErr directly.
	soloDefer := apprun.NewScript("solodefer",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		c.Defer(func() { panic("solo boom") })
		return func() error { return nil }
	})
	if err := soloDefer.RunArgs(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "solo boom") {
		t.Fatalf("expected solo defer panic error, got %v", err)
	}

	// Empty summary title with email destination and stdout write failure.
	mailOk := &mockMailer{}
	emptyTitleMail := apprun.NewScript("mailapp",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSummaryMailer(mailOk),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		c.AddSummary("")
		return func() error { return nil }
	})
	if err := emptyTitleMail.RunArgs(context.Background(), []string{"--summary-to", "email"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mailOk.subject, "mailapp") {
		t.Fatalf("expected app name fallback in subject, got %q", mailOk.subject)
	}

	writeFailApp := apprun.NewScript("wfail",
		apprun.WithIO(strings.NewReader(""), errWriter{}, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		c.AddSummary("wfail")
		return func() error { return nil }
	})
	if err := writeFailApp.RunArgs(context.Background(), nil); err == nil {
		t.Fatal("expected stdout write failure")
	}

	// Summary format none / invalid / json error / invalid dest / missing mailer / mailer error.
	failingMailer := &errMailer{err: errors.New("smtp down")}
	for _, tc := range []struct {
		name    string
		args    []string
		mailer  apprun.SummaryMailer
		badJSON bool
		wantErr string
	}{
		{name: "none", args: []string{"--summary-format", "none"}},
		{name: "bad-format", args: []string{"--summary-format", "xml"}, wantErr: "unknown summary format"},
		{name: "bad-dest", args: []string{"--summary-to", "pager"}, wantErr: "unknown summary destination"},
		{name: "no-mailer", args: []string{"--summary-to", "email"}, wantErr: "no SummaryMailer configured"},
		{name: "mailer-err", args: []string{"--summary-to", "email"}, mailer: failingMailer, wantErr: "smtp down"},
		{name: "json-err", args: []string{"--summary-format", "json"}, badJSON: true, wantErr: "unsupported type"},
	} {
		stdout.Reset()
		sApp := apprun.NewScript("sum",
			apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
			apprun.WithSummaryMailer(tc.mailer),
			apprun.WithSignals(),
		).AddScript(func(c *apprun.Cmd) func() error {
			sum := c.AddSummary("sum")
			if tc.badJSON {
				sum.SetField("bad", make(chan int))
			}
			return func() error { return nil }
		})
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
	intApp := apprun.NewScript("int",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		c.AddSummary("int")
		return func() error {
			cancel()
			return errors.New("aborted")
		}
	})
	if err := intApp.RunArgs(ctx, nil); err == nil {
		t.Fatal("expected aborted error")
	}
	if !strings.Contains(stdout.String(), "[interrupted]") {
		t.Fatalf("expected [interrupted] in summary, got %q", stdout.String())
	}

	// ModeServer: error return, panic, and shutdown timeout.
	errSrv := apprun.NewServer("srv",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		return func() error { return errors.New("bind failed") }
	})
	if err := errSrv.RunArgs(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "bind failed") {
		t.Fatalf("expected bind failed, got %v", err)
	}

	stdout.Reset()
	panicSrv := apprun.NewServer("srv",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		c.AddSummary("srv")
		return func() error { panic("srv boom") }
	})
	if err := panicSrv.RunArgs(context.Background(), nil); apprun.ExitCode(err) != 2 {
		t.Fatalf("expected exit code 2, got %v", err)
	}
	if !strings.Contains(stdout.String(), "[panicked]") {
		t.Fatalf("expected [panicked] summary for server panic, got %q", stdout.String())
	}

	timeoutCtx, timeoutCancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	timeoutSrv := apprun.NewServer("srv",
		apprun.WithIO(strings.NewReader(""), &stdout, &stderr),
		apprun.WithShutdownTimeout(20*time.Millisecond),
		apprun.WithSignals(),
	).AddScript(func(c *apprun.Cmd) func() error {
		return func() error {
			close(started)
			<-release
			return nil
		}
	})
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
		for i := 0; i < 3; i++ {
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
		for i := 0; i < 3; i++ {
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
		for i := 0; i < 3; i++ {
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
