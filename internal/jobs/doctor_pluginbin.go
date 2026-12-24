package jobs

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Old versions of the binary in the plugin's data directory (doctor --fix). The plugin's bootstrap
// installs every version as <data>/bin/agent-jobs-<version>, points the stable launcher at the newest
// and never deletes: a version may still be running as the daemon or under a job. Doctor removes the
// others only when it can show that nothing uses them; in every doubt they stay.

// pluginDataIDChars are the characters of a plugin id that Claude Code does not keep in the name of
// the plugin's data directory (<config>/plugins/data/<id>, each of them replaced by "-").
var pluginDataIDChars = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// pluginBinaryMinAge is how old a version must be before doctor removes it.
const pluginBinaryMinAge = time.Hour

// binaries reports the old versions and, with fix, removes the ones nothing uses.
func (d *doctorRun) binaries() DoctorBinaries {
	var rep DoctorBinaries
	if !d.plug.Proven {
		rep.Note = "old versions of the plugin's binary are not looked at: the plugin is not proven installed and enabled"
		return rep
	}
	rep.Dir = filepath.Join(d.env.ClaudeConfigDir, "plugins", "data", pluginDataIDChars.ReplaceAllString(d.plug.ID, "-"), "bin")
	st, err := os.Lstat(rep.Dir)
	if err != nil {
		return rep // the plugin has installed no binary: nothing to say
	}
	if !st.IsDir() {
		rep.Note = rep.Dir + " is not a plain directory (a symlink?): nothing in it is removed"
		return rep
	}
	ents, err := os.ReadDir(rep.Dir)
	if err != nil {
		rep.Note = rep.Dir + " cannot be read: nothing in it is removed"
		return rep
	}
	var versions []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), DoctorPluginName+"-") && e.Type().IsRegular() {
			versions = append(versions, filepath.Join(rep.Dir, e.Name()))
		}
	}
	sort.Strings(versions)
	keepAll := func(why string) DoctorBinaries {
		for _, v := range versions {
			if v != rep.Active {
				rep.Kept = append(rep.Kept, v)
			}
		}
		if len(rep.Kept) > 0 {
			rep.Note = "old versions are kept: " + why
		}
		return rep
	}
	// The launcher must point at one of the versions: that one is the new version.
	active, err := filepath.EvalSymlinks(d.env.Launcher)
	if err != nil {
		return keepAll("the launcher " + d.env.Launcher + " does not resolve")
	}
	realDir, err := filepath.EvalSymlinks(rep.Dir)
	if err != nil || filepath.Dir(active) != realDir {
		return keepAll("the launcher " + d.env.Launcher + " does not point into the plugin's data directory, so which version is in use is not known")
	}
	rep.Active = filepath.Join(rep.Dir, filepath.Base(active))
	if len(versions) <= 1 {
		return rep
	}
	// The daemon must have been restarted on the new version.
	info, err := readDaemonInfo(d.env.StateDir)
	if err != nil {
		return keepAll("no running daemon is recorded (daemon.json), so it is not proven to run the new version; start it and run doctor again")
	}
	exe, err := os.Readlink(filepath.Join(d.env.ProcRoot, strconv.Itoa(info.PID), "exe"))
	if err != nil {
		return keepAll("the daemon (pid " + strconv.Itoa(info.PID) + ") is not running, or what it runs cannot be read here (no /proc)")
	}
	if exe != active {
		return keepAll("the daemon (pid " + strconv.Itoa(info.PID) + ") does not run the new version yet; restart it and run doctor again")
	}
	// A job started by the old daemon still calls the old binary for its hooks.
	if d.env.RunningJobs == nil {
		return keepAll("the running jobs cannot be counted")
	}
	if n, err := d.env.RunningJobs(); err != nil {
		return keepAll("the running jobs cannot be counted (" + err.Error() + ")")
	} else if n > 0 {
		return keepAll(strconv.Itoa(n) + " jobs are running and may use an old version; run doctor again when they are done")
	}
	// No process (another agent's daemon, a job's wrapper, an MCP server) may run an old version.
	procs, err := os.ReadDir(d.env.ProcRoot)
	if err != nil {
		return keepAll("the running processes cannot be listed")
	}
	inUse := map[string]int{}
	for _, p := range procs {
		pid, err := strconv.Atoi(p.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join(d.env.ProcRoot, p.Name())
		exe, _ := os.Readlink(filepath.Join(dir, "exe"))
		cmdline, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
		for _, v := range versions {
			real := filepath.Join(realDir, filepath.Base(v))
			if strings.TrimSuffix(exe, deletedSuffix) == real || bytes.Contains(cmdline, []byte(v)) || bytes.Contains(cmdline, []byte(real)) {
				inUse[v] = pid
			}
		}
	}
	// A settings file may still call a version by its path (another agent's hook, which doctor keeps).
	named := map[string]string{}
	for _, t := range d.targets() {
		b, _, err := readDoctorFile(t.path)
		if err != nil {
			continue
		}
		for _, v := range versions {
			if bytes.Contains(b, []byte(v)) || bytes.Contains(b, []byte(filepath.Join(realDir, filepath.Base(v)))) {
				named[v] = t.path
			}
		}
	}
	var used []string
	for _, v := range versions {
		st, err := os.Lstat(v)
		switch pid, busy := inUse[v]; {
		case v == rep.Active:
		case named[v] != "":
			rep.Kept = append(rep.Kept, v)
			used = append(used, filepath.Base(v)+" (a settings file names it: "+named[v]+")")
		case busy:
			rep.Kept = append(rep.Kept, v)
			used = append(used, filepath.Base(v)+" (pid "+strconv.Itoa(pid)+")")
		case err != nil || d.env.Now().Sub(st.ModTime()) < pluginBinaryMinAge:
			// A file this fresh may be an install that is still running.
			rep.Kept = append(rep.Kept, v)
			used = append(used, filepath.Base(v)+" (written within the last hour)")
		case !d.fix:
			rep.Removable = append(rep.Removable, v)
		default:
			if err := os.Remove(v); err != nil {
				rep.Kept = append(rep.Kept, v)
				used = append(used, filepath.Base(v)+" ("+err.Error()+")")
				continue
			}
			rep.Removed = append(rep.Removed, v)
		}
	}
	if len(used) > 0 {
		rep.Note = "kept because it is or may be in use: " + strings.Join(used, ", ")
	}
	return rep
}
