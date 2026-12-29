package run

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// LogLevel orders diagnostics like Java's logback levels, most severe first.
// Task output is never a diagnostic and must not be passed to Logf.
type LogLevel int

const (
	LogError LogLevel = iota
	LogWarn
	LogInfo
	LogDebug
	LogTrace
)

var (
	logLevelNames = [...]string{"error", "warn", "info", "debug", "trace"}
	logLevelTags  = [...]string{"ERROR", "WARN", "INFO", "DEBUG", "TRACE"}
)

// ParseLogLevel accepts Java's lowercase names only.
func ParseLogLevel(name string) (LogLevel, error) {
	for i, want := range logLevelNames {
		if name == want {
			return LogLevel(i), nil
		}
	}
	return 0, fmt.Errorf("unknown log level %q (use error, warn, info, debug or trace)", name)
}

var diag = struct {
	sync.Mutex
	level   LogLevel
	w       io.Writer
	stamped bool
}{level: LogInfo}

// SetDiagnostics selects the visible level and destination for Logf. The
// default console keeps bare messages; a log file or stdout (-L) gets a
// timestamp and level, like Java's appender.
func SetDiagnostics(level LogLevel, w io.Writer, stamped bool) {
	diag.Lock()
	defer diag.Unlock()
	diag.level, diag.w, diag.stamped = level, w, stamped
}

// Logf writes one diagnostic line when level is visible.
func Logf(level LogLevel, format string, args ...any) {
	diag.Lock()
	defer diag.Unlock()
	if level > diag.level {
		return
	}
	w := diag.w
	if w == nil {
		w = os.Stderr
	}
	if diag.stamped {
		fmt.Fprintf(w, "%s [%s] ", time.Now().Format("2006-01-02 15:04:05.000 -0700"), logLevelTags[level])
	}
	fmt.Fprintf(w, format+"\n", args...)
}
