package procguard

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBatchRuns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my tools")
	os.MkdirAll(dir, 0o755)
	file := filepath.Join(dir, "a.cmd")
	os.WriteFile(file, []byte("@echo [%1] [%2] [%3]\r\n@exit /b 5\r\n"), 0o644)
	cmd := exec.Command(file, "two words", "", "a&b")
	Setup(cmd)
	FixBatch(cmd)
	out, _ := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 5 || strings.TrimSpace(string(out)) != `["two words"] [""] ["a&b"]` {
		t.Fatalf("%v: %s", cmd.ProcessState, out)
	}
}
