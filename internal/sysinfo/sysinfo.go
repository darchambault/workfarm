// Package sysinfo reports what a worker has: cores, memory, free disk,
// GPUs and how busy its processors are. It feeds the daemon's status, which
// --host auto and the mDNS record read.
package sysinfo

import (
	"runtime"
	"sync"
	"time"
)

// Info is a snapshot of the machine.
type Info struct {
	OS         string
	Arch       string
	Cores      int
	RAMTotalMB uint64
	RAMFreeMB  uint64
	DiskFreeMB uint64 // on the volume of the path given to Read
	GPUs       []string
	BusyPct    int // processor time in use over the last sample, 0-100; -1 unknown
}

var (
	gpuOnce sync.Once
	gpus    []string
)

// Read returns the machine's current state; dir names the volume whose free
// space counts (the daemon's data folder).
func Read(dir string) Info {
	gpuOnce.Do(func() { gpus = readGPUs() })
	in := Info{OS: runtime.GOOS, Arch: runtime.GOARCH, Cores: runtime.NumCPU(), GPUs: gpus, BusyPct: busy.get()}
	in.RAMTotalMB, in.RAMFreeMB = readMemory()
	in.DiskFreeMB = readDiskFree(dir)
	return in
}

// FreeCores is the number of cores not in use, by the last load sample.
func (in Info) FreeCores() float64 {
	if in.BusyPct < 0 {
		return float64(in.Cores)
	}
	return float64(in.Cores) * float64(100-in.BusyPct) / 100
}

// busy samples processor load in the background, so Read never waits.
var busy = &loadSampler{pct: -1}

type loadSampler struct {
	once sync.Once
	mu   sync.Mutex
	pct  int
}

func (l *loadSampler) get() int {
	l.once.Do(func() {
		go func() {
			idle0, total0, ok := readCPUTimes()
			if !ok {
				return
			}
			for {
				time.Sleep(5 * time.Second)
				idle1, total1, ok := readCPUTimes()
				if !ok {
					return
				}
				if dt := total1 - total0; dt > 0 {
					p := int(100 - 100*(idle1-idle0)/dt)
					l.mu.Lock()
					l.pct = max(0, min(100, p))
					l.mu.Unlock()
				}
				idle0, total0 = idle1, total1
			}
		}()
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pct
}

// SampleBusy measures processor load over d, for a caller that cannot wait
// for the background sampler's first reading; -1 if unknown.
func SampleBusy(d time.Duration) int {
	idle0, total0, ok := readCPUTimes()
	if !ok {
		return -1
	}
	time.Sleep(d)
	idle1, total1, ok := readCPUTimes()
	if !ok || total1 <= total0 {
		return -1
	}
	return max(0, min(100, int(100-100*(idle1-idle0)/(total1-total0))))
}
