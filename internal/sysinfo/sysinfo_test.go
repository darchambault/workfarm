package sysinfo

import (
	"os"
	"runtime"
	"testing"
)

func TestRead(t *testing.T) {
	in := Read(os.TempDir())
	if in.Cores < 1 || in.OS != runtime.GOOS {
		t.Errorf("cores %d, os %q", in.Cores, in.OS)
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "linux" {
		if in.RAMTotalMB == 0 || in.RAMFreeMB == 0 || in.RAMFreeMB > in.RAMTotalMB+1024 {
			t.Errorf("memory: total %d MB, free %d MB", in.RAMTotalMB, in.RAMFreeMB)
		}
		if in.DiskFreeMB == 0 {
			t.Error("no free disk reported")
		}
	}
	t.Logf("%+v", in)
}
