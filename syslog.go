//go:build !windows

package apprun

import (
	"io"
	"log/syslog"
)

func openSyslog(tag string) (io.WriteCloser, error) {
	return syslog.New(syslog.LOG_INFO|syslog.LOG_USER, tag)
}
