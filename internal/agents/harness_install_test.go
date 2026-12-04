package agents

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMissingHarnessUsesGuestInstallerWithoutAccountEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("ANTHROPIC_API_KEY", "test-only")
	installer := filepath.Join(dir, "installer")
	script := `#!/bin/sh
test "$1" = codex && test -z "${ANTHROPIC_API_KEY-}" && test "$HOME" = /root
`
	if err := os.WriteFile(installer, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	if err := ensureHarnessInstalled(t.Context(), "codex", installer); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installer, []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := ensureHarnessInstalled(t.Context(), "codex", installer); err == nil {
		t.Fatal("installer failure was hidden")
	}
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := ensureHarnessInstalled(t.Context(), "codex", installer); err != nil {
		t.Fatalf("installed harness triggered installation: %v", err)
	}
}
