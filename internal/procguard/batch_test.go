package procguard

import "testing"

func TestBatchLine(t *testing.T) {
	got := batchLine(`C:\Windows\cmd.exe`, `C:\my tools\a.cmd`, []string{"two words", "x", "", `say "hi"`, "a&b"})
	want := `"C:\Windows\cmd.exe" /d /s /c ""C:\my tools\a.cmd" "two words" x "" "say ""hi""" "a&b""`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if !isBatch(`x\A.CMD`) || isBatch("cmd.exe") {
		t.Error("isBatch")
	}
}
