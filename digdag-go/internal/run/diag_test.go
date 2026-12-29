package run

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestParseLogLevelAcceptsOnlyJavaNames(t *testing.T) {
	if got, err := ParseLogLevel("warn"); err != nil || got != LogWarn {
		t.Fatalf("warn: got %v, %v", got, err)
	}
	for _, bad := range []string{"WARN", "INFO", "foo", ""} {
		if _, err := ParseLogLevel(bad); err == nil {
			t.Fatalf("%q: expected error", bad)
		}
	}
}

func TestLogfGatesByLevelAndKeepsConsoleBare(t *testing.T) {
	var buf bytes.Buffer
	SetDiagnostics(LogWarn, &buf, false)
	t.Cleanup(func() { SetDiagnostics(LogInfo, os.Stderr, false) })
	Logf(LogInfo, "hidden")
	Logf(LogWarn, "shown")
	if got := buf.String(); got != "shown\n" {
		t.Fatalf("console output: %q", got)
	}
}

func TestLogfStampedFileHasLevelTag(t *testing.T) {
	var buf bytes.Buffer
	SetDiagnostics(LogError, &buf, true)
	t.Cleanup(func() { SetDiagnostics(LogInfo, os.Stderr, false) })
	Logf(LogError, "boom")
	if got := buf.String(); !strings.HasSuffix(got, " [ERROR] boom\n") {
		t.Fatalf("stamped output: %q", got)
	}
}
