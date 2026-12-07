package cityagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gastownhall/gascity-operator/internal/agentstate"
)

const testCity = "example-city"

// fakeSteps stands for the identity, seed and register steps.
type fakeSteps struct {
	dir string

	identities atomic.Int64
	seeds      atomic.Int64
	registers  atomic.Int64

	seedFailures int64 // the first N seeds fail
	// registerCreates makes Register create the "registered" witness, as a real
	// gc register does; registerErr is what it then returns.
	registerCreates bool
	registerErr     error
}

func (f *fakeSteps) Identities(context.Context) error { f.identities.Add(1); return nil }

func (f *fakeSteps) Seed(context.Context) error {
	if f.seeds.Add(1) <= f.seedFailures {
		return errors.New("clone failed")
	}
	return nil
}

func (f *fakeSteps) Register(context.Context) error {
	f.registers.Add(1)
	if f.registerCreates {
		_ = os.WriteFile(filepath.Join(f.dir, "registered"), nil, 0o644)
	}
	return f.registerErr
}

type harness struct {
	t      *testing.T
	a      *Agent
	cfg    Config
	dir    string
	steps  *fakeSteps
	base   string
	cancel context.CancelFunc
	done   chan struct{}
	runErr error
	store  net.Listener
}

func baseConfig(t *testing.T, storePort int) Config {
	cfg := DefaultConfig()
	cfg.CityName = testCity
	cfg.CityDir = "/gc/cities/" + testCity
	cfg.Source = SourceExisting
	cfg.DoltHost = "127.0.0.1"
	cfg.DoltPort = storePort
	cfg.DoltDatabase = "example_city"
	cfg.Listen = freeAddr(t)
	cfg.SupervisorAddr = freeAddr(t)
	cfg.GCBin = os.Args[0]
	cfg.StateDir = t.TempDir()
	cfg.PollInterval = 30 * time.Millisecond
	cfg.RetryInterval = 80 * time.Millisecond
	cfg.BackoffMin = 20 * time.Millisecond
	cfg.BackoffMax = 80 * time.Millisecond
	cfg.StopTimeout = 5 * time.Second
	return cfg
}

// newHarness builds an agent against the fake gc and a listening "Dolt".
func newHarness(t *testing.T, env map[string]string, mutate func(*Config, *fakeSteps)) *harness {
	t.Helper()
	store, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	go func() {
		for {
			c, err := store.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	cfg := baseConfig(t, store.Addr().(*net.TCPAddr).Port)
	dir := fakeEnv(t, cfg.SupervisorAddr, testCity, env)
	steps := &fakeSteps{dir: dir, registerCreates: true}
	if mutate != nil {
		mutate(&cfg, steps)
	}
	h := &harness{t: t, cfg: cfg, dir: dir, steps: steps, store: store, base: "http://" + cfg.Listen}
	h.a = New(cfg, steps)
	h.a.logf = t.Logf
	return h
}

func (h *harness) start() {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.done = make(chan struct{})
	go func() { h.runErr = h.a.Run(ctx); close(h.done) }()
	h.t.Cleanup(h.stop)
	eventually(h.t, "the probe server", 5*time.Second, func() bool {
		r, err := http.Get(h.base + "/healthz")
		if err != nil {
			return false
		}
		r.Body.Close()
		return true
	})
}

func (h *harness) stop() {
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(10 * time.Second):
		h.t.Error("the agent did not stop")
	}
}

func (h *harness) status(path string) int {
	r, err := http.Get(h.base + path)
	if err != nil {
		return 0
	}
	defer r.Body.Close()
	_, _ = io.Copy(io.Discard, r.Body)
	return r.StatusCode
}

func (h *harness) state() agentstate.State {
	r, err := http.Get(h.base + "/state")
	if err != nil {
		return agentstate.State{}
	}
	defer r.Body.Close()
	var s agentstate.State
	_ = json.NewDecoder(r.Body).Decode(&s)
	return s
}

func TestReadyz503Then200(t *testing.T) {
	h := newHarness(t, map[string]string{"FAKE_GC_OPEN_MS": "700"}, nil)
	h.start()

	// While the city route answers 404 the Pod is alive but not ready.
	eventually(t, "the city to be registered", 5*time.Second, func() bool { return h.state().Registered })
	if got := h.status("/readyz"); got != http.StatusServiceUnavailable {
		t.Fatalf("/readyz before the city opens = %d, want 503", got)
	}
	if s := h.state(); s.CityOpen || s.Phase == agentstate.PhaseOpen {
		t.Fatalf("state says open too early: %+v", s)
	}
	// /healthz stays 200 for the whole time.
	deadline := time.Now().Add(3 * time.Second)
	for h.status("/readyz") != http.StatusOK {
		if got := h.status("/healthz"); got != http.StatusOK {
			t.Fatalf("/healthz = %d while the city was opening", got)
		}
		if time.Now().After(deadline) {
			t.Fatal("/readyz never became 200")
		}
		time.Sleep(20 * time.Millisecond)
	}
	eventually(t, "the state to follow", 3*time.Second, func() bool { return h.state().CityOpen })
	s := h.state()
	if !s.Registered || !s.Seeded || !s.SupervisorRunning || s.GCVersion != "v9.9.9" || s.Phase != agentstate.PhaseOpen {
		t.Fatalf("unexpected state once open: %+v", s)
	}
	if s.LastError != "" {
		t.Fatalf("unexpected error: %q", s.LastError)
	}
}

func TestSupervisorRestarted(t *testing.T) {
	h := newHarness(t, map[string]string{"FAKE_GC_EXIT_MS": "150", "FAKE_GC_EXIT_RUNS": "3"}, func(c *Config, _ *fakeSteps) {
		c.RetryInterval = time.Hour // keeps the register pause out of the way
	})
	var mu sync.Mutex
	var pauses []time.Duration
	h.a.after = func(d time.Duration) <-chan time.Time {
		if d <= h.cfg.BackoffMax {
			mu.Lock()
			pauses = append(pauses, d)
			mu.Unlock()
		}
		return time.After(d)
	}
	h.start()
	eventually(t, "gc to be started four times", 10*time.Second, func() bool {
		return h.state().SupervisorRestarts >= 3 && h.state().SupervisorRunning
	})
	// The fourth run stays up and the city opens.
	eventually(t, "the city to open after the restarts", 5*time.Second, func() bool { return h.status("/readyz") == 200 })
	if got := readFile(h.dir, "runs"); got != "4" {
		t.Fatalf("gc ran %q times, want 4", got)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []time.Duration{20 * time.Millisecond, 40 * time.Millisecond, 80 * time.Millisecond}
	if len(pauses) < 3 {
		t.Fatalf("pauses %v, want at least %v", pauses, want)
	}
	for i, w := range want {
		if pauses[i] != w {
			t.Fatalf("pause %d = %s, want %s (all: %v)", i, pauses[i], w, pauses)
		}
	}
	if h.state().SupervisorRestarts != 3 {
		t.Fatalf("restarts = %d, want 3", h.state().SupervisorRestarts)
	}
}

func TestNextBackoffGrowsThenCaps(t *testing.T) {
	min, max := time.Second, 30*time.Second
	var got []time.Duration
	d := time.Duration(0)
	for i := 0; i < 8; i++ {
		d = nextBackoff(d, min, max)
		got = append(got, d)
	}
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30, 30}
	for i := range want {
		if got[i] != want[i]*time.Second {
			t.Fatalf("step %d = %s, want %s (all: %v)", i, got[i], want[i]*time.Second, got)
		}
	}
}

func TestReregisterAfterDrop(t *testing.T) {
	h := newHarness(t, nil, nil)
	h.start()
	eventually(t, "the first registration", 5*time.Second, func() bool { return h.state().Registered })
	if n := h.steps.registers.Load(); n != 1 {
		t.Fatalf("register called %d times at first, want 1", n)
	}
	// The city disappears from the supervisor's list.
	if err := os.Remove(filepath.Join(h.dir, "registered")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second registration", 5*time.Second, func() bool { return h.steps.registers.Load() == 2 })
	eventually(t, "the city to be listed again", 5*time.Second, func() bool { return h.state().Registered })
	time.Sleep(400 * time.Millisecond)
	if n := h.steps.registers.Load(); n != 2 {
		t.Fatalf("register called %d times, want exactly 2", n)
	}
}

func TestGracefulStopForwardsSIGTERM(t *testing.T) {
	h := newHarness(t, nil, nil)
	h.start()
	eventually(t, "the city to open", 5*time.Second, func() bool { return h.status("/readyz") == 200 })
	begin := time.Now()
	h.cancel()
	select {
	case <-h.done:
		if h.runErr != nil {
			t.Fatalf("Run returned %v after a clean stop", h.runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not exit")
	}
	if time.Since(begin) > 3*time.Second {
		t.Fatalf("the stop took %s", time.Since(begin))
	}
	if readFile(h.dir, "term") != "1" {
		t.Fatal("gc did not receive SIGTERM")
	}
}

func TestGracefulStopKillsAtTheLimit(t *testing.T) {
	h := newHarness(t, map[string]string{"FAKE_GC_IGNORE_TERM": "1"}, func(c *Config, _ *fakeSteps) {
		c.StopTimeout = 400 * time.Millisecond
	})
	h.start()
	eventually(t, "the city to open", 5*time.Second, func() bool { return h.status("/readyz") == 200 })
	pid, _ := strconv.Atoi(readFile(h.dir, "pid"))
	begin := time.Now()
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent did not exit")
	}
	took := time.Since(begin)
	if took < 350*time.Millisecond || took > 3*time.Second {
		t.Fatalf("stop took %s, want about the 400ms limit", took)
	}
	if readFile(h.dir, "term") != "" {
		t.Fatal("the fake was meant to ignore SIGTERM")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("gc (pid %d) is still there after the kill: %v", pid, err)
	}
}

func TestHealthzNeverTouchesStore(t *testing.T) {
	h := newHarness(t, nil, nil)
	h.start()
	eventually(t, "the city to open", 5*time.Second, func() bool { return h.status("/readyz") == 200 })
	dials := h.a.storeDials.Load()
	if dials < 1 {
		t.Fatal("the agent never waited for the store")
	}
	// The Dolt server goes away. Nothing the agent does afterwards may
	// depend on it.
	h.store.Close()
	hits := len(readFile(h.dir, "health-hits"))
	for i := 0; i < 30; i++ {
		if got := h.status("/healthz"); got != http.StatusOK {
			t.Fatalf("/healthz = %d with the store down", got)
		}
		time.Sleep(30 * time.Millisecond)
	}
	if now := h.a.storeDials.Load(); now != dials {
		t.Fatalf("the agent dialed the store again: %d -> %d", dials, now)
	}
	if after := len(readFile(h.dir, "health-hits")); after <= hits {
		t.Fatalf("gc /health was not polled (%d -> %d)", hits, after)
	}
	if h.status("/readyz") != 200 {
		t.Fatal("/readyz must not depend on the store either")
	}
}

func TestWaitsForTheStoreBeforeStartingGC(t *testing.T) {
	h := newHarness(t, nil, nil)
	port := h.store.Addr().(*net.TCPAddr).Port
	h.store.Close()
	h.start()
	time.Sleep(300 * time.Millisecond)
	if n := h.steps.seeds.Load(); n != 0 {
		t.Fatalf("seeded %d times before the store answered", n)
	}
	if readFile(h.dir, "runs") != "" {
		t.Fatal("gc started before the store answered")
	}
	if got := h.status("/healthz"); got != http.StatusOK {
		t.Fatalf("/healthz = %d while waiting for the store", got)
	}
	if s := h.state(); s.Phase != agentstate.PhaseInitializing || s.LastError == "" {
		t.Fatalf("state while waiting: %+v", s)
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Skipf("the store port was taken meanwhile: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	eventually(t, "the city to open once the store is back", 5*time.Second, func() bool { return h.status("/readyz") == 200 })
	if s := h.state(); s.LastError != "" {
		t.Fatalf("the store message was not cleared: %q", s.LastError)
	}
}

func TestSeedIsRetriedEveryRetryInterval(t *testing.T) {
	cfg := baseConfig(t, 1)
	cfg.RetryInterval = time.Minute
	steps := &fakeSteps{seedFailures: 3}
	a := New(cfg, steps)
	a.logf = t.Logf
	a.dial = func(context.Context, string) error { return nil }
	var pauses []time.Duration
	a.after = func(d time.Duration) <-chan time.Time {
		pauses = append(pauses, d)
		c := make(chan time.Time, 1)
		c <- time.Time{}
		return c
	}
	if err := a.prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := steps.seeds.Load(); got != 4 {
		t.Fatalf("seed ran %d times, want 4", got)
	}
	if len(pauses) != 3 {
		t.Fatalf("pauses = %v, want three", pauses)
	}
	for _, p := range pauses {
		if p != time.Minute {
			t.Fatalf("pause = %s, want one minute", p)
		}
	}
	s := a.State()
	if !s.Seeded || s.Phase != agentstate.PhaseStarting || s.LastError != "" {
		t.Fatalf("state after the seed: %+v", s)
	}
}

func TestSeedErrorIsPublishedInOurWords(t *testing.T) {
	cfg := baseConfig(t, 1)
	steps := &fakeSteps{seedFailures: 1 << 30}
	a := New(cfg, steps)
	a.logf = t.Logf
	a.dial = func(context.Context, string) error { return nil }
	ctx, cancel := context.WithCancel(context.Background())
	a.after = func(time.Duration) <-chan time.Time { cancel(); return make(chan time.Time) }
	_ = a.prepare(ctx)
	if got := a.State().LastError; got != "seed failed: clone failed" {
		t.Fatalf("LastError = %q", got)
	}
	if a.State().Phase != agentstate.PhaseSeeding {
		t.Fatalf("phase = %s", a.State().Phase)
	}
}

func TestHealthzFailsWhenALiveGCStopsAnswering(t *testing.T) {
	cfg := baseConfig(t, 1)
	cfg.HealthStall = 60 * time.Second
	a := New(cfg, NopSteps{})
	now := time.Now()
	a.now = func() time.Time { return now }
	if ok, _ := a.Healthy(); !ok {
		t.Fatal("no gc yet: must be healthy")
	}
	a.sup, a.supSince = &Proc{done: make(chan struct{})}, now
	if ok, _ := a.Healthy(); !ok {
		t.Fatal("just started: must be healthy")
	}
	now = now.Add(61 * time.Second)
	if ok, _ := a.Healthy(); ok {
		t.Fatal("a live gc silent for 61s must make /healthz fail")
	}
	a.lastOK = now
	if ok, _ := a.Healthy(); !ok {
		t.Fatal("gc answered: must be healthy again")
	}
}

func TestConfigValidate(t *testing.T) {
	good := baseConfig(t, 3307)
	good.Source = SourceGit
	good.GitURL = "https://git.example.com/team/example-city.git"
	if err := good.Validate(); err != nil {
		t.Fatalf("good config refused: %v", err)
	}
	cases := map[string]func(*Config){
		"credentials in the URL": func(c *Config) { c.GitURL = "https://user:token@git.example.com/x.git" },
		"ssh url":                func(c *Config) { c.GitURL = "git@git.example.com:x.git" },
		"plain http":             func(c *Config) { c.GitURL = "http://git.example.com/x.git" },
		"path escape":            func(c *Config) { c.GitPath = "../x" },
		"name and dir differ":    func(c *Config) { c.CityDir = "/gc/cities/other" },
		"bad source":             func(c *Config) { c.Source = "svn" },
		"no dolt":                func(c *Config) { c.DoltHost = "" },
	}
	for name, mutate := range cases {
		c := good
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestScrubURLs(t *testing.T) {
	in := "fatal: unable to access 'https://oauth2:s3cret@git.example.com/x.git/': 403 and http://u@h/"
	out := ScrubURLs(in)
	if strings.Contains(out, "s3cret") || strings.Contains(out, "oauth2") || strings.Contains(out, "u@h") {
		t.Fatalf("not scrubbed: %s", out)
	}
	if !strings.Contains(out, "https://***@git.example.com/x.git/") {
		t.Fatalf("host lost: %s", out)
	}
}

// gc keeps the reason a city does not load and lists it on /v0/cities. The
// agent publishes it, in one bounded line, and drops it once the city opens.
func TestCityLoadErrorIsPublishedThenCleared(t *testing.T) {
	msg := "provider catalog is missing referenced providers:\n- agent \"worker\": provider \"copilot\": add [providers.copilot] base = \"builtin:copilot\"\nRun `gc doctor --fix` to add missing builtin provider aliases."
	h := newHarness(t, map[string]string{"FAKE_GC_CITY_ERROR": msg}, nil)
	h.start()

	eventually(t, "the load error to be published", 5*time.Second, func() bool {
		return strings.Contains(h.state().LastError, "provider catalog is missing referenced providers")
	})
	s := h.state()
	if strings.ContainsAny(s.LastError, "\n\r\t") {
		t.Fatalf("the message is not on one line: %q", s.LastError)
	}
	if !strings.Contains(s.LastError, `provider "copilot"`) || !strings.Contains(s.LastError, "[providers.copilot]") {
		t.Fatalf("the cause is cut: %q", s.LastError)
	}
	if s.CityOpen || s.Phase == agentstate.PhaseOpen {
		t.Fatalf("a city that does not load is reported open: %+v", s)
	}
	if got := h.status("/readyz"); got != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d, want 503", got)
	}

	// The configuration is fixed: gc drops the error and opens the city.
	if err := os.WriteFile(filepath.Join(h.dir, "healed"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the city to open", 5*time.Second, func() bool { return h.state().CityOpen })
	eventually(t, "the stale error to go", 5*time.Second, func() bool { return h.state().LastError == "" })
}

func TestCityLoadErrorIsBoundedAndScrubbed(t *testing.T) {
	long := "gc: bad config at https://oauth2:s3cr3t-token@git.example.com/team/city.git " + strings.Repeat("x", 5000)
	h := newHarness(t, map[string]string{"FAKE_GC_CITY_ERROR": long}, nil)
	h.start()
	eventually(t, "the load error to be published", 5*time.Second, func() bool { return h.state().LastError != "" })
	got := h.state().LastError
	if n := len([]rune(got)); n > maxCityErrorRunes+len("the city does not open: ") {
		t.Fatalf("the message has %d characters", n)
	}
	if strings.Contains(got, "s3cr3t-token") {
		t.Fatalf("the message leaks a credential: %q", got)
	}
}

// The message has one owner: another step that reports and then clears its own
// error does not wipe it, and the next poll puts it back.
func TestCityLoadErrorSurvivesOtherSteps(t *testing.T) {
	h := newHarness(t, map[string]string{"FAKE_GC_CITY_ERROR": "agent \"a\": provider \"p\" is missing"}, nil)
	h.start()
	eventually(t, "the load error to be published", 5*time.Second, func() bool { return h.state().LastError != "" })
	// Another step reports, then clears, its own error: the load error stays.
	h.a.setErr(errRegister, "register failed: gc register exited with code 1")
	h.a.clearErr(errRegister)
	eventually(t, "the load error to be published again", 5*time.Second, func() bool {
		return strings.Contains(h.state().LastError, `provider "p" is missing`)
	})
}

// The state says which step an error comes from, and only that step takes it
// away: the operator reads the source to decide which event to write.
func TestErrorSourceTravelsWithTheError(t *testing.T) {
	a := New(baseConfig(t, 1), NopSteps{})
	a.logf = t.Logf
	a.setErr(errRegister, "register failed: gc register exited with code 1: loading city.toml: x")
	if s := a.State(); s.LastErrorSource != agentstate.ErrorSourceRegister || s.LastError == "" {
		t.Fatalf("state = %+v", s)
	}
	a.clearErr(errSeed) // another step: nothing changes
	if s := a.State(); s.LastErrorSource != agentstate.ErrorSourceRegister || s.LastError == "" {
		t.Fatalf("a step took away another's error: %+v", s)
	}
	a.clearErr(errRegister)
	if s := a.State(); s.LastErrorSource != "" || s.LastError != "" {
		t.Fatalf("the error was not cleared: %+v", s)
	}
	// Every source the agent uses is one the operator knows.
	for _, src := range []string{errStore, errIdentity, errSeed, errRegister, errGC, errCity, errForeign} {
		if src == "" {
			t.Fatal("an error source is empty")
		}
	}
}

// A gc register that fails, and a city that never shows up on the supervisor's
// list: the cause of the failure is what the agent publishes.
func TestFailedRegisterPublishesItsCause(t *testing.T) {
	cause := "gc register exited with code 1: loading city.toml: parsing config: toml: line 334: expected value"
	h := newHarness(t, nil, func(_ *Config, s *fakeSteps) {
		s.registerCreates = false
		s.registerErr = errors.New(cause)
	})
	h.start()
	eventually(t, "the register error to be published", 10*time.Second, func() bool {
		return h.state().LastError == "register failed: "+cause
	})
	if got := h.state().LastErrorSource; got != agentstate.ErrorSourceRegister {
		t.Fatalf("source = %q", got)
	}
}
