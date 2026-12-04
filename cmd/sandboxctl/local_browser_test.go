package main

import (
	"strings"
	"testing"
)

func TestChromeStartupDiagnosticsPreferFirstFatalLine(t *testing.T) {
	var output chromeStderr
	for _, part := range []string{
		strings.Repeat("startup detail\n", 400), "[1020:FA", "TAL:zygote] No usable sandbox!\n",
		"[1030:FATAL] another error\n", strings.Repeat("stack trace\n", 400),
	} {
		if n, err := output.Write([]byte(part)); n != len(part) || err != nil {
			t.Fatalf("diagnostic writer returned %d: %v", n, err)
		}
	}
	if got := output.detail(); got != "[1020:FATAL:zygote] No usable sandbox!" {
		t.Fatalf("unexpected Chrome startup message %q", got)
	}
}
