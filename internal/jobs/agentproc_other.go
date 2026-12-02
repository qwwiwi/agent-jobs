//go:build !linux && !darwin

package jobs

import "errors"

// platformAgentProc: no process table is read on this OS, so an agent session is told by its
// environment alone.
func platformAgentProc(int) (agentProc, error) {
	return agentProc{}, errors.New("no process table on this OS")
}
