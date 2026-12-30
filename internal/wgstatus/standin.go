package wgstatus

import (
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/darchambault/workfarm/internal/procguard"
)

// StandInFlag makes workfarm's stand-in for workgate say what it is. The real
// workgate refuses it.
const StandInFlag = "--stand-in"

// StandInAnswer is what the stand-in then prints.
const StandInAnswer = "workfarm stand-in for workgate"

var standIns struct {
	sync.Mutex
	known map[string]standIn
}

type standIn struct {
	size int64
	mod  time.Time
	is   bool
}

// StandIn reports whether the program at path is workfarm's stand-in for
// workgate. The answer is kept until the file changes.
func StandIn(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	standIns.Lock()
	defer standIns.Unlock()
	if k, ok := standIns.known[path]; ok && k.size == info.Size() && k.mod.Equal(info.ModTime()) {
		return k.is
	}
	cmd := exec.Command(path, StandInFlag)
	procguard.Setup(cmd)
	out, _ := cmd.Output()
	is := strings.TrimSpace(string(out)) == StandInAnswer
	if standIns.known == nil {
		standIns.known = map[string]standIn{}
	}
	standIns.known[path] = standIn{info.Size(), info.ModTime(), is}
	return is
}
