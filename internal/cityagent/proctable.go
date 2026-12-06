package cityagent

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// ProcInfo is what the agent needs to know about a process of the Pod.
type ProcInfo struct {
	Pid  int
	PPid int
	Args []string // the command line, Args[0] first
}

// ProcTable lists and signals the processes of the Pod. It is an interface, like
// Steps, so that the recovery from a foreign supervisor is tested without
// signalling anything real; Procs is what starts processes, this is what finds
// the ones nobody here started.
type ProcTable interface {
	List() ([]ProcInfo, error)
	Signal(pid int, sig syscall.Signal) error
}

// procFS reads /proc.
type procFS struct{ root string }

func newProcFS() ProcTable { return procFS{root: "/proc"} }

func (p procFS) Signal(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }

// List returns every process with a command line. A zombie has none, and a
// process that exits while the table is read is skipped.
func (p procFS) List() ([]ProcInfo, error) {
	entries, err := os.ReadDir(p.root)
	if err != nil {
		return nil, fmt.Errorf("cannot read the process table: %w", err)
	}
	var out []ProcInfo
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(p.root, e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(p.root, e.Name(), "stat"))
		if err != nil {
			continue
		}
		ppid, ok := parentFromStat(string(stat))
		if !ok {
			continue
		}
		args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
		out = append(out, ProcInfo{Pid: pid, PPid: ppid, Args: args})
	}
	return out, nil
}

// parentFromStat reads the parent PID out of /proc/PID/stat: "pid (comm) state
// ppid ...". The command name may hold spaces and parentheses, so the fields
// are counted from the last closing parenthesis.
func parentFromStat(stat string) (int, bool) {
	i := strings.LastIndex(stat, ")")
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(stat[i+1:])
	if len(f) < 2 {
		return 0, false
	}
	n, err := strconv.Atoi(f[1])
	return n, err == nil
}

// isSupervisorRun tells whether args is `<gc> supervisor run`, however gc was
// reached: gc starts the supervisor it forks by its absolute path, the agent by
// the name it was configured with, so only the base names are compared.
func isSupervisorRun(args []string, gcBin string) bool {
	return len(args) >= 3 && args[1] == "supervisor" && args[2] == "run" &&
		filepath.Base(args[0]) == filepath.Base(gcBin)
}
