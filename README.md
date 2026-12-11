# apprun

Pluggable application runner for Go CLIs, scripts, and servers, paired with [appconf](https://github.com/dowhaus/appconf).

## Features

- **Value-returning & persistent flags:** Command builders register local (`c.RegisterString(..., opts...)`) or inherited (`c.RegisterPersistentString(..., opts...)`) flags with optional validation/dependency rules (`Required()`, `Requires(...)`, `RequiresWhen(...)`, `ConflictsWith(...)`, `OneOf(...)`), receive resolved values directly (CLI flag > config file > env var > default), and return a `func() error` closure executed after strict `command [subcommands] [--flags]` validation succeeds. Plural flags (`RegisterStrings`, `RegisterInts`, `RegisterDurations`) accept space-separated tokens (`--tags a b c`) as well as commas or repeats, while singular flags reject multiple values.
- **Global config & flags:** Built-in `--version`/`-V`, `--config`/`-c`, `--env`/`-e`, `--update`/`-u` (dry-run by default), `--log-level`, `--log-format`, `--log-output` (`stderr`, `stdout`, `syslog`, or file path), `--verbose`/`-v`, `--quiet`/`-q`, `--summary-format`, `--summary-email-to`, `--always-email-summary`, `--error-email-to`, `--warn-email-to`, plus a built-in `help` subcommand at every command level (`app help`, `app sub help`) and root `version` and `FindConfig(appName, filename, dirs...)` config discovery (checks binary dir, `.`, optional `dirs`, `/opt/<app>`, `/srv/<app>`, `/etc/<app>`, and `/etc/<app>/secrets`) and `NewSMTPMailerFromConfig(appName, dirs...)`. Use `WithNoDefaultFlags()` to opt out of opinionated default globals.
- **Compile-time version:** `apprun.Version` defaults to `"dev"` and can be overridden in release builds via `-ldflags "-X github.com/dowhaus/apprun.Version=vX.Y.Z"`.
- **Root context & signals:** Creates a signal-aware root `context.Context` (`SIGINT`, `SIGTERM`) accessible via `c.Context()` so cancellation propagates downstream.
- **LIFO `Defer` & panic recovery:** `c.Defer` / `c.DeferErr` cleanups run on normal exit, error, signal interruption, or recovered panic.
- **Thread-safe run summary & email alerts:** `s := c.AddSummary("title")` tracks counters, fields, lines, warnings, and errors across goroutines, always prints to pipeable `stdout` (text or JSON), and optionally emails non-empty summaries (`--summary-email-to`, overridable via `SetShouldEmail` or `--always-email-summary`). Encountered warnings and errors can also be emailed to `--warn-email-to` and `--error-email-to`.
- **Default `slog` & stdio separation:** Configures `slog.SetDefault` to write structured logs to `stderr` by default (or `stdout`, native `syslog`, or a file path via `--log-output` / `<APP>_LOG_OUTPUT`); summaries and command output go to `stdout`; piped stdin helpers (`HasPipedStdin`, `ReadStdinLines`) are built in.

## Minimal `main.go`

```go
package main

import (
	"github.com/dowhaus/apprun"
	"mytool/internal/cmd"
)

func main() {
	myApp := apprun.NewCLI(cmd.RootCmd, "mytool", "Example tool")
	myApp.Run()
}
```

And in `internal/cmd/root.go`:

```go
func RootCmd(c *apprun.Cmd) func() error {
	sum := c.AddSummary("mytool")

	return func() error {
		env := c.GetString("env")
		update := c.GetBool("update")
		if update {
			slog.Info("applying changes", "env", env)
		} else {
			slog.Info("would apply changes", "env", env)
		}
		sum.Inc("processed")
		return nil
	}
}
```

## License

BSD 2-Clause. See [LICENSE](LICENSE).
