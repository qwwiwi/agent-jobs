//go:build !linux && !darwin

package jobs

// systemHostLoad reads nothing on this system: the start gate is inactive (no value ever blocks a start).
func systemHostLoad() HostLoad { return HostLoad{} }
