package watch

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestChanges(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "sub", "deep"), 0o755)
	os.MkdirAll(filepath.Join(root, ".git"), 0o755)
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := Changes(ctx, root, func(rel string) bool { return Under(rel, ".git") })
	if err != nil {
		t.Fatal(err)
	}
	expect := func(what string, want bool) {
		t.Helper()
		select {
		case _, ok := <-ch:
			if !want {
				t.Errorf("%s: a change was reported", what)
			} else if !ok {
				t.Fatalf("%s: channel closed", what)
			}
		case <-time.After(5 * time.Second):
			if want {
				t.Errorf("%s: no change reported", what)
			}
		}
	}
	time.Sleep(100 * time.Millisecond)
	os.WriteFile(filepath.Join(root, "sub", "deep", "a.txt"), []byte("x"), 0o644)
	expect("a new file two folders down", true)
	time.Sleep(300 * time.Millisecond)
	for len(ch) > 0 {
		<-ch
	}
	os.WriteFile(filepath.Join(root, ".git", "index"), []byte("x"), 0o644)
	expect("a write under a skipped folder", false)

	cancel()
	select {
	case _, ok := <-ch:
		for ok {
			_, ok = <-ch
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the channel did not close after cancel")
	}
}
