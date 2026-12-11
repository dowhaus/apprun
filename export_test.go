package apprun

// SetExecutablePathForTest overrides os.Executable in FindConfig and returns a cleanup func.
func SetExecutablePathForTest(fn func() (string, error)) func() {
	prev := executablePath
	executablePath = fn
	return func() { executablePath = prev }
}

// NewSMTPMailerFromConfigWithEnvForTest constructs a mailer using custom env lookup for tests.
func NewSMTPMailerFromConfigWithEnvForTest(appName string, env map[string]string, dirs ...string) SummaryMailer {
	return newSMTPMailerFromConfig(appName, func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok && v != ""
	}, dirs...)
}
