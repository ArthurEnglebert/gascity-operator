package cityagent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// realAgent is an agent that runs the real steps (so a real `register`, played
// by the fake gc) and adopts what is orphaned below it, as PID 1 does in a Pod.
// The test process stands for the Pod's PID 1: the children of the agent are
// its children.
func realAgent(t *testing.T, env map[string]string) *harness {
	t.Helper()
	h := newHarness(t, env, nil)
	bin := fakeBins(t)
	cfg := h.cfg
	cfg.GCBin = filepath.Join(bin, "gc")
	cfg.GitBin, cfg.DoltBin, cfg.BdBin = filepath.Join(bin, "git"), filepath.Join(bin, "dolt"), filepath.Join(bin, "bd")
	cfg.Source = SourceExisting
	cfg.CityDir = filepath.Join(t.TempDir(), testCity)
	cfg.RegisterTimeout = 20 * time.Second
	cfg.Subreaper = true
	if err := os.MkdirAll(filepath.Join(cfg.CityDir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.CityDir, "city.toml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	h.cfg = cfg
	h.a = NewAgent(cfg)
	h.a.logf = t.Logf
	h.a.steps.(*cmdSteps).logf = t.Logf // NewAgent gave the steps the agent's own logger
	// Whatever a failing test leaves running below this process is stopped.
	t.Cleanup(func() { stopStrays(t, cfg.GCBin) })
	return h
}

// supervisorsBelowUs lists the gc supervisor run processes whose parent is this
// process, whoever started them.
func supervisorsBelowUs(t *testing.T, gcBin string) []ProcInfo {
	t.Helper()
	list, err := newProcFS().List()
	if err != nil {
		t.Fatal(err)
	}
	var out []ProcInfo
	for _, p := range list {
		if p.PPid == os.Getpid() && isSupervisorRun(p.Args, gcBin) {
			out = append(out, p)
		}
	}
	return out
}

func stopStrays(t *testing.T, gcBin string) {
	for _, p := range supervisorsBelowUs(t, gcBin) {
		_ = syscall.Kill(p.Pid, syscall.SIGKILL)
	}
}

// onlyTheAgentsChild waits for the state in which the agent's child is the one
// and only gc supervisor run below the agent, and returns its PID.
func (h *harness) onlyTheAgentsChild(within time.Duration) int {
	h.t.Helper()
	pid := 0
	eventually(h.t, "the agent's child to be the only gc supervisor run", within, func() bool {
		st := h.state()
		if !st.SupervisorRunning || st.SupervisorPID == 0 {
			return false
		}
		procs := supervisorsBelowUs(h.t, h.cfg.GCBin)
		if len(procs) != 1 || procs[0].Pid != int(st.SupervisorPID) {
			return false
		}
		pid = int(st.SupervisorPID)
		return true
	})
	return pid
}

// anotherChild waits for the agent's child to be one that is not old, and
// then for it to be the only one: right after the kill the agent has not seen
// the old child go, and /state still shows it.
func (h *harness) anotherChild(old int, within time.Duration) int {
	h.t.Helper()
	eventually(h.t, "a new child of the agent", within, func() bool {
		pid := int(h.state().SupervisorPID)
		return pid != 0 && pid != old
	})
	return h.onlyTheAgentsChild(within)
}

// The race of the e2e step 7: the supervisor is told to stop and releases its
// socket before it is gone; a `gc register` that is in flight finds no
// supervisor and starts one, detached. When the agent's child is gone the
// foreign one holds the place, and the agent's new child can only say "already
// running". The agent must put things back by itself.
func TestRegisterStartingASupervisorDuringTheStop(t *testing.T) {
	h := realAgent(t, map[string]string{
		"FAKE_GC_REGISTER_SPAWN": "term",
		"FAKE_GC_STOP_MS":        "400",
	})
	h.start()
	eventually(t, "the city to open", 10*time.Second, func() bool { return h.status("/readyz") == 200 })
	first := h.onlyTheAgentsChild(5 * time.Second)

	if err := syscall.Kill(first, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the register to have started its supervisor", 5*time.Second, func() bool {
		return exists(filepath.Join(h.dir, "spawned"))
	})
	second := h.anotherChild(first, 15*time.Second)
	if second == first {
		t.Fatalf("the agent's child is still PID %d, which was told to stop", first)
	}
	if n := h.state().SupervisorRestarts; n != 1 {
		t.Fatalf("supervisorRestarts = %d, want 1: one child died, one was started", n)
	}
	eventually(t, "the error to be cleared", 5*time.Second, func() bool { return h.state().LastError == "" })
	eventually(t, "the city to be open", 5*time.Second, func() bool { return h.status("/readyz") == 200 })
}

// A gc register that is running when the child exits must not go on running,
// for it may start a supervisor of its own after the agent has looked.
func TestRegisterIsStoppedWhenTheChildExits(t *testing.T) {
	h := realAgent(t, map[string]string{
		"FAKE_GC_REGISTER_SPAWN":    "delay",
		"FAKE_GC_REGISTER_DELAY_MS": "1500",
	})
	h.start()
	eventually(t, "the city to open", 10*time.Second, func() bool { return h.status("/readyz") == 200 })
	first := h.onlyTheAgentsChild(5 * time.Second)
	// The register waits for this before it starts counting its delay.
	if err := os.WriteFile(filepath.Join(h.dir, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(first, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	second := h.anotherChild(first, 15*time.Second)
	if second == first {
		t.Fatal("the agent's child was not started again")
	}
	// The register would have started its supervisor by now.
	time.Sleep(2 * time.Second)
	if exists(filepath.Join(h.dir, "spawned")) {
		t.Fatal("the gc register went on after the agent's child exited and started a supervisor")
	}
	h.onlyTheAgentsChild(time.Second)
}

// A gc supervisor run that is already there, below the agent, when the agent
// starts: it is stopped, the agent's own child is started, and it is not
// counted as a restart.
func TestForeignSupervisorIsStoppedBeforeTheChildStarts(t *testing.T) {
	h := realAgent(t, map[string]string{"FAKE_GC_STOP_MS": "300"})
	foreign := exec.Command(h.cfg.GCBin, "supervisor", "run")
	foreign.Env = os.Environ()
	if err := foreign.Start(); err != nil {
		t.Fatal(err)
	}
	foreignPid := foreign.Process.Pid
	eventually(t, "the foreign supervisor to listen", 5*time.Second, func() bool {
		return exists(filepath.Join(h.dir, "pid"))
	})

	h.start()
	seen := false
	eventually(t, "the foreign supervisor to be told about", 10*time.Second, func() bool {
		if strings.Contains(h.state().LastError, "another gc supervisor run holds the place") {
			seen = true
		}
		return seen
	})
	child := h.onlyTheAgentsChild(15 * time.Second)
	if child == foreignPid {
		t.Fatal("the foreign supervisor is the agent's child")
	}
	if err := syscall.Kill(foreignPid, 0); err == nil {
		// Not reaped yet is fine, as long as it is a zombie: the table does not list it.
		for _, p := range supervisorsBelowUs(t, h.cfg.GCBin) {
			if p.Pid == foreignPid {
				t.Fatalf("the foreign supervisor (PID %d) is still running", foreignPid)
			}
		}
	}
	eventually(t, "the error to be cleared", 5*time.Second, func() bool { return h.state().LastError == "" })
	if n := h.state().SupervisorRestarts; n != 0 {
		t.Fatalf("supervisorRestarts = %d, want 0: nothing was restarted", n)
	}
	eventually(t, "the city to open", 10*time.Second, func() bool { return h.status("/readyz") == 200 })
}

// ghostTable is the real process table plus one gc supervisor run that cannot
// be stopped (a process stuck in the kernel) until the test lets it go.
type ghostTable struct {
	ProcTable
	mu   sync.Mutex
	pid  int
	args []string
	gone bool
}

func (g *ghostTable) List() ([]ProcInfo, error) {
	list, err := g.ProcTable.List()
	g.mu.Lock()
	defer g.mu.Unlock()
	if err == nil && !g.gone {
		list = append(list, ProcInfo{Pid: g.pid, PPid: os.Getpid(), Args: g.args})
	}
	return list, err
}

func (g *ghostTable) Signal(pid int, sig syscall.Signal) error {
	if pid == g.pid {
		return nil // survives SIGTERM, and SIGKILL
	}
	return g.ProcTable.Signal(pid, sig)
}

func (g *ghostTable) release() {
	g.mu.Lock()
	g.gone = true
	g.mu.Unlock()
}

// The head of the loop's reclaim ends on "does not stop": the foreign one is
// still listed after SIGKILL. The loop starts the child all the same, in the
// same turn, and no reclaim comes before the child exits. When the foreign one
// finally goes and the child holds the place, the message (which sends the
// reader to delete a healthy Pod) must go too, with no help from a reclaim.
func TestDoesNotStopIsClearedOnceTheChildHoldsThePlace(t *testing.T) {
	h := realAgent(t, nil)
	ghost := &ghostTable{ProcTable: h.a.table, pid: 4000000, args: []string{h.cfg.GCBin, "supervisor", "run"}}
	ghost.gone = true // not there yet
	h.a.table = ghost
	h.a.cfg.StopTimeout = 300 * time.Millisecond
	h.a.killWait = 200 * time.Millisecond
	h.start()
	eventually(t, "the city to open", 10*time.Second, func() bool { return h.status("/readyz") == 200 })
	first := h.onlyTheAgentsChild(5 * time.Second)

	ghost.mu.Lock()
	ghost.gone = false
	ghost.mu.Unlock()
	if err := syscall.Kill(first, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a new child of the agent", 15*time.Second, func() bool {
		pid := int(h.state().SupervisorPID)
		return pid != 0 && pid != first
	})
	ghost.release()
	eventually(t, "the city to open again", 10*time.Second, func() bool { return h.status("/readyz") == 200 })
	eventually(t, "the error to be cleared", 5*time.Second, func() bool { return h.state().LastError == "" })
}
