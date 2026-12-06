package cityagent

import (
	"context"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeTable is a process table the test controls. A process leaves it when it
// gets a signal it does not ignore.
type fakeTable struct {
	mu      sync.Mutex
	procs   []ProcInfo
	ignore  map[int]syscall.Signal // pid -> the strongest signal it survives: SIGTERM, or SIGKILL for none
	signals []sent
}

type sent struct {
	pid int
	sig syscall.Signal
}

func (f *fakeTable) List() ([]ProcInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ProcInfo(nil), f.procs...), nil
}

func (f *fakeTable) Signal(pid int, sig syscall.Signal) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signals = append(f.signals, sent{pid, sig})
	if sig == syscall.SIGKILL || f.ignore[pid] != syscall.SIGTERM {
		for i, p := range f.procs {
			if p.Pid == pid {
				f.procs = append(f.procs[:i], f.procs[i+1:]...)
				break
			}
		}
	}
	return nil
}

func (f *fakeTable) sent() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sent(nil), f.signals...)
}

func supervisorEntry(pid, ppid int) ProcInfo {
	return ProcInfo{Pid: pid, PPid: ppid, Args: []string{"/usr/local/bin/gc", "supervisor", "run"}}
}

// reclaimAgent is an agent with a fake table, enough to call reclaim.
func reclaimAgent(table ProcTable) *Agent {
	cfg := DefaultConfig()
	cfg.GCBin = "gc"
	cfg.StopTimeout = 200 * time.Millisecond
	a := New(cfg, NopSteps{})
	a.table = table
	a.killWait = 200 * time.Millisecond
	a.logf = func(string, ...any) {}
	return a
}

func TestReclaimSignalsOnlyTheSupervisorsBelowTheAgent(t *testing.T) {
	self := os.Getpid()
	tab := &fakeTable{procs: []ProcInfo{
		supervisorEntry(100, self),
		supervisorEntry(101, 4242), // another parent: not the agent's
		{Pid: 102, PPid: self, Args: []string{"gc", "supervisor", "status"}},
		{Pid: 103, PPid: self, Args: []string{"gc", "register", "/gc/cities/x", "--name", "x"}},
		{Pid: 104, PPid: self, Args: []string{"/usr/bin/other", "supervisor", "run"}},
		{Pid: 105, PPid: self, Args: []string{"gc", "supervisor"}},
		{Pid: 106, PPid: self, Args: []string{"sh", "-c", "gc supervisor run"}},
	}}
	a := reclaimAgent(tab)
	if n := a.reclaim(t.Context()); n != 1 {
		t.Fatalf("reclaim found %d, want 1", n)
	}
	got := tab.sent()
	if len(got) != 1 || got[0] != (sent{100, syscall.SIGTERM}) {
		t.Fatalf("signals %v, want only SIGTERM to 100", got)
	}
	if a.State().LastError != "" {
		t.Fatalf("LastError = %q after a clean stop", a.State().LastError)
	}
}

func TestReclaimWithNothingToDoSignalsNothing(t *testing.T) {
	self := os.Getpid()
	tab := &fakeTable{procs: []ProcInfo{
		supervisorEntry(101, 4242),
		{Pid: 103, PPid: self, Args: []string{"gc", "register"}},
	}}
	a := reclaimAgent(tab)
	if n := a.reclaim(t.Context()); n != 0 {
		t.Fatalf("reclaim found %d, want 0", n)
	}
	if got := tab.sent(); len(got) != 0 {
		t.Fatalf("signals %v, want none", got)
	}
}

func TestReclaimKillsWhatIgnoresSIGTERM(t *testing.T) {
	self := os.Getpid()
	tab := &fakeTable{
		procs:  []ProcInfo{supervisorEntry(100, self), supervisorEntry(101, self)},
		ignore: map[int]syscall.Signal{100: syscall.SIGTERM},
	}
	a := reclaimAgent(tab)
	if n := a.reclaim(t.Context()); n != 2 {
		t.Fatalf("reclaim found %d, want 2", n)
	}
	want := []sent{{100, syscall.SIGTERM}, {101, syscall.SIGTERM}, {100, syscall.SIGKILL}}
	got := tab.sent()
	if len(got) != len(want) {
		t.Fatalf("signals %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("signals %v, want %v", got, want)
		}
	}
	if a.State().LastError != "" {
		t.Fatalf("LastError = %q after the stop", a.State().LastError)
	}
}

// A foreign supervisor that survives even SIGKILL (a process stuck in the
// kernel) is reported, in a sentence, and does not hold the agent for long.
func TestReclaimReportsWhatCannotBeStopped(t *testing.T) {
	self := os.Getpid()
	tab := &stuckTable{fakeTable: fakeTable{procs: []ProcInfo{supervisorEntry(100, self)}}}
	a := reclaimAgent(tab)
	begin := time.Now()
	a.reclaim(t.Context())
	if time.Since(begin) > 3*time.Second {
		t.Fatalf("reclaim took %s", time.Since(begin))
	}
	if got := a.State().LastError; !strings.Contains(got, "does not stop") {
		t.Fatalf("LastError = %q", got)
	}
	// The process finally goes: the next look, which comes before the next start
	// of the agent's child, takes the message away.
	tab.fakeTable.mu.Lock()
	tab.fakeTable.procs = nil
	tab.fakeTable.mu.Unlock()
	if n := a.reclaim(t.Context()); n != 0 {
		t.Fatalf("reclaim found %d, want 0", n)
	}
	if got := a.State().LastError; got != "" {
		t.Fatalf("LastError = %q once nothing holds the place", got)
	}
}

type stuckTable struct{ fakeTable }

func (s *stuckTable) Signal(pid int, sig syscall.Signal) error {
	s.fakeTable.mu.Lock()
	s.fakeTable.signals = append(s.fakeTable.signals, sent{pid, sig})
	s.fakeTable.mu.Unlock()
	return nil
}

func TestReclaimGivesUpWhenTheAgentStops(t *testing.T) {
	self := os.Getpid()
	tab := &stuckTable{fakeTable: fakeTable{procs: []ProcInfo{supervisorEntry(100, self)}}}
	a := reclaimAgent(tab)
	a.cfg.StopTimeout = time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	begin := time.Now()
	a.reclaim(ctx)
	if time.Since(begin) > 2*time.Second {
		t.Fatalf("reclaim went on for %s after the agent was told to stop", time.Since(begin))
	}
}

func TestBlockedByForeign(t *testing.T) {
	for _, c := range []struct {
		name    string
		code    int
		uptime  time.Duration
		foreign int
		want    bool
	}{
		{"already running, at once, foreign found", 1, 50 * time.Millisecond, 1, true},
		{"crash with code 1 and no foreign", 1, 50 * time.Millisecond, 0, false},
		{"code 1 after a long life", 1, time.Hour, 1, false},
		{"stopped by SIGTERM while a foreign one appeared", 0, 50 * time.Millisecond, 1, false},
		{"killed while a foreign one appeared", 137, 50 * time.Millisecond, 1, false},
	} {
		if got := blockedByForeign(c.code, c.uptime, c.foreign); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// signalRecorder passes the table through and records the signals instead of
// sending them, and adds decoys to what it lists.
type signalRecorder struct {
	real ProcTable
	mu   sync.Mutex
	got  []sent
}

func (r *signalRecorder) List() ([]ProcInfo, error) {
	l, err := r.real.List()
	self := os.Getpid()
	return append(l,
		supervisorEntry(999991, 4242),
		ProcInfo{Pid: 999992, PPid: self, Args: []string{"gc", "register"}},
		ProcInfo{Pid: 999993, PPid: self, Args: []string{"gc", "supervisor", "status"}},
	), err
}

func (r *signalRecorder) Signal(pid int, sig syscall.Signal) error {
	r.mu.Lock()
	r.got = append(r.got, sent{pid, sig})
	r.mu.Unlock()
	return nil
}

// When everything goes well, nothing is signalled: not the agent's child, which
// is looked for when it is gone and never while it lives, and not the other gc
// commands. A child that exits by itself is started again, still without one.
func TestNothingIsSignalledWhenAllGoesWell(t *testing.T) {
	h := newHarness(t, map[string]string{"FAKE_GC_EXIT_MS": "150", "FAKE_GC_EXIT_RUNS": "2"}, func(c *Config, _ *fakeSteps) {
		c.Subreaper = true
	})
	rec := &signalRecorder{real: newProcFS()}
	h.a.table = rec
	h.start()
	eventually(t, "two restarts and the city open", 10*time.Second, func() bool {
		return h.state().SupervisorRestarts >= 2 && h.status("/readyz") == 200
	})
	time.Sleep(300 * time.Millisecond)
	restarts := h.state().SupervisorRestarts
	h.stop()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.got) != 0 {
		t.Fatalf("signals sent: %v, want none", rec.got)
	}
	if restarts != 2 {
		t.Fatalf("supervisorRestarts = %d, want 2", restarts)
	}
}

func TestParentFromStat(t *testing.T) {
	for _, c := range []struct {
		stat string
		want int
		ok   bool
	}{
		{"32425 (gc) S 1 32425 32425 0 -1", 1, true},
		{"77 (a b) c) R 12 77 77 0 -1", 12, true},
		{"garbage", 0, false},
		{"5 (x) S", 0, false},
	} {
		got, ok := parentFromStat(c.stat)
		if got != c.want || ok != c.ok {
			t.Errorf("%q: %d,%v want %d,%v", c.stat, got, ok, c.want, c.ok)
		}
	}
}

func TestIsSupervisorRun(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"gc", "supervisor", "run"}, true},
		{[]string{"/usr/local/bin/gc", "supervisor", "run"}, true},
		{[]string{"gc", "supervisor", "run", "--x"}, true},
		{[]string{"gc", "supervisor", "start"}, false},
		{[]string{"gc", "supervisor"}, false},
		{[]string{"gcc", "supervisor", "run"}, false},
		{[]string{"sh", "-c", "gc supervisor run"}, false},
		{nil, false},
	} {
		if got := isSupervisorRun(c.args, "/opt/bin/gc"); got != c.want {
			t.Errorf("%v: %v, want %v", c.args, got, c.want)
		}
	}
}
