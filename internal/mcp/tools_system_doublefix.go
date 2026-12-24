package mcp

import (
	"fmt"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

// addDoubleInstall fills system_doctor's double_install: the report of `agent-jobs doctor`, never the fix.
func addDoubleInstall(m *jobs.Manager, out *SystemDoctorOutput) {
	env, err := m.DoctorFixEnv()
	if err != nil {
		out.Warnings = append(out.Warnings, "double install not checked: "+err.Error())
		return
	}
	rep := jobs.DoctorFix(env, false)
	out.DoubleInstall = &rep
	if n := rep.Removable + len(rep.Binaries.Removable); n > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("%d hand-installed entries or old binaries duplicate the plugin (double_install); "+
			"`agent-jobs doctor --fix --agent %s` removes them after a backup", n, m.Agent))
	}
}
