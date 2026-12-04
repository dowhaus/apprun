# apprun

Pluggable application runner for Go CLIs, scripts, and servers, paired with [appconf](https://github.com/dowhaus/appconf).

## Features

- **Value-returning flag registration:** Command builders register flags via `c.RegisterString(...)`, `c.RegisterDuration(...)`, etc., receive resolved values directly (CLI flag > config file > env var > default), and return a `func() error` closure executed after flag and argument validation succeeds.
- **Global config & flags:** Built-in `--help`/`-h`, `--version`/`-V`, `--config`/`-c`, `--log-level`, `--log-format`, `--verbose`/`-v`, `--quiet`/`-q`, `--summary-format`, `--summary-to`, plus `help` and `version` subcommands.
- **Root context & signals:** Creates a signal-aware root `context.Context` (`SIGINT`, `SIGTERM`) accessible via `c.Context()` so cancellation propagates downstream.
- **LIFO `Defer` & panic recovery:** `c.Defer` / `c.DeferErr` cleanups run on normal exit, error, signal interruption, or recovered panic.
- **Thread-safe run summary:** `s := c.AddSummary("title")` tracks counters, fields, lines, and errors across goroutines and automatically flushes to pipeable `stdout` (text or JSON) or email (`NewSMTPMailer`) via a global defer—even if the process panics or is interrupted.
- **Clean stdio separation:** Structured `slog` logs go to `stderr`; summaries and command output go to `stdout`; piped stdin helpers (`HasPipedStdin`, `ReadStdinLines`) are built in.

## Minimal `main.go`

```go
package main

import (
	"github.com/dowhaus/apprun"
	"mytool/internal/cmd"
)

func main() {
	apprun.NewCLI("mytool", apprun.WithVersion("0.1.0")).
		AddScript(cmd.RootCmd).
		RunMain()
}
```

And in `internal/cmd/root.go`:

```go
func RootCmd(c *apprun.Cmd) func() error {
	env := c.RegisterString("env", "e", "dev", "target environment")
	sum := c.AddSummary("mytool")

	return func() error {
		ctx := c.Context()
		c.Logger().Info("starting", "env", env, "cancelled", ctx.Err() != nil)
		sum.Inc("processed")
		return nil
	}
}
```

## License

BSD 2-Clause. See [LICENSE](LICENSE).
