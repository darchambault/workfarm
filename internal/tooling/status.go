package tooling

import (
	"github.com/darchambault/workfarm/internal/project"
	"github.com/darchambault/workfarm/internal/wfpb"
)

// MachineOf is what a worker's status says it has, for requirements.
func MachineOf(st *wfpb.WorkerStatus) project.Machine {
	m := project.Machine{RAMTotalMB: st.RamTotalMb, GPUs: len(st.Gpus), UnityLicensed: st.UnityLicensed,
		Toolchains: st.Toolchains, Unity: map[string][]string{}}
	for _, u := range st.Unity {
		m.Unity[u.Version] = u.Modules
	}
	return m
}

// UnityVersions lists the editor versions in a status.
func UnityVersions(st *wfpb.WorkerStatus) []string {
	var out []string
	for _, u := range st.Unity {
		out = append(out, u.Version)
	}
	return out
}
