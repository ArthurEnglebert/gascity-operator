package cityagent

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gastownhall/gascity-operator/internal/agentstate"
)

// Steps are the three things the agent does before and around the
// supervisor. They are an interface so that the state machine is tested
// without git, gc or a real city.
type Steps interface {
	// Identities sets the git and Dolt identities, idempotently.
	Identities(ctx context.Context) error
	// Seed creates the city directory once. It returns nil at once when the
	// directory has already been seeded.
	//
	// The errors of every step are composed by the step in its own words and
	// end up in /state: they never contain the output of a command, with the
	// one exception of Register (one bounded line of gc's, see there).
	Seed(ctx context.Context) error
	// Register asks gc to register the city. A failed call is not a failed
	// registration: the agent decides by what /v0/cities lists.
	Register(ctx context.Context) error
}

// NopSteps does nothing and always succeeds.
type NopSteps struct{}

func (NopSteps) Identities(context.Context) error { return nil }
func (NopSteps) Seed(context.Context) error       { return nil }
func (NopSteps) Register(context.Context) error   { return nil }

// Sources of a message in LastError. A message is cleared by the step that
// set it, never by another.
const (
	errStore    = agentstate.ErrorSourceStore
	errIdentity = agentstate.ErrorSourceIdentity
	errSeed     = agentstate.ErrorSourceSeed
	errRegister = agentstate.ErrorSourceRegister
	errGC       = agentstate.ErrorSourceGC
	errCity     = agentstate.ErrorSourceCity    // gc lists the city but cannot open it
	errForeign  = agentstate.ErrorSourceForeign // a gc supervisor run that is not the agent's holds the place
)

// registrationDropPolls is how many consecutive polls may miss the city on
// /v0/cities, after it was seen, before the agent registers it again.
const registrationDropPolls = 3

// Agent is the city agent.
type Agent struct {
	cfg      Config
	steps    Steps
	procs    *Procs
	table    ProcTable
	killWait time.Duration // how long a SIGKILLed foreign supervisor may take to be gone
	gc       *gcAPI
	logf     func(format string, args ...any)

	// Injectable for tests.
	now   func() time.Time
	after func(time.Duration) <-chan time.Time
	dial  func(ctx context.Context, addr string) error

	mu       sync.Mutex
	state    agentstate.State
	errSrc   string
	sup      *Proc           // the live gc process, nil between restarts
	supSince time.Time       // when sup was started
	supRun   context.Context // done when sup exits or is being stopped; what gc register runs under
	lastOK   time.Time       // when gc last answered /health

	// Used only by the poll goroutine.
	everListed bool
	missing    int
	regBusy    atomic.Bool
	regWG      sync.WaitGroup // the gc register in flight, if any

	storeDials atomic.Int64 // counted for tests
}

// New returns an agent. steps may be NopSteps.
func New(cfg Config, steps Steps) *Agent {
	return &Agent{
		cfg:      cfg,
		steps:    steps,
		procs:    NewProcs(),
		table:    newProcFS(),
		killWait: foreignKillWait,
		gc:       newGCAPI(cfg.SupervisorAddr),
		logf:     log.New(os.Stderr, "city-agent: ", log.LstdFlags|log.LUTC).Printf,
		now:      time.Now,
		after:    time.After,
		dial: func(ctx context.Context, addr string) error {
			d := net.Dialer{Timeout: 2 * time.Second}
			c, err := d.DialContext(ctx, "tcp", addr)
			if err != nil {
				return err
			}
			return c.Close()
		},
		state: agentstate.State{Phase: agentstate.PhaseInitializing},
	}
}

// State returns a copy of the document served on /state.
func (a *Agent) State() agentstate.State {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.state
	s.UpdatedAt = a.now().UTC()
	return s
}

func (a *Agent) update(f func(s *agentstate.State)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f(&a.state)
}

// setErr records a message the agent composed. The raw output of commands
// goes to the container's log and never here.
func (a *Agent) setErr(src, msg string) {
	a.mu.Lock()
	a.errSrc = src
	a.state.LastError = msg
	a.state.LastErrorSource = src
	a.mu.Unlock()
	a.logf("%s", msg)
}

func (a *Agent) clearErr(src string) {
	a.mu.Lock()
	if a.errSrc == src {
		a.errSrc = ""
		a.state.LastError = ""
		a.state.LastErrorSource = ""
	}
	a.mu.Unlock()
}

// Healthy tells whether the kubelet should leave the container alone: true
// unless a live gc has not answered /health for longer than HealthStall. The
// store is never consulted.
func (a *Agent) Healthy() (bool, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sup == nil {
		return true, ""
	}
	last := a.lastOK
	if a.supSince.After(last) {
		last = a.supSince
	}
	if a.now().Sub(last) > a.cfg.HealthStall {
		return false, "the supervisor does not answer"
	}
	return true, ""
}

// Run does the agent's work until ctx is done, then stops gc cleanly. It
// returns nil after a clean stop.
func (a *Agent) Run(ctx context.Context) error {
	if err := a.cfg.Validate(); err != nil {
		return err
	}
	if a.cfg.Subreaper {
		if err := BecomeSubreaper(); err != nil {
			a.logf("%v", err)
		}
	}
	reapCtx, stopReap := context.WithCancel(context.Background())
	defer stopReap()
	go a.procs.ReapLoop(reapCtx)

	srv := &http.Server{Addr: a.cfg.Listen, Handler: a.Handler(), ReadHeaderTimeout: 5 * time.Second}
	ln, err := net.Listen("tcp", a.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", a.cfg.Listen, err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	if err := a.prepare(ctx); err != nil {
		return nil // ctx was cancelled while preparing: nothing is running yet
	}

	supDone := make(chan struct{})
	go func() {
		defer close(supDone)
		a.superviseGC(ctx)
	}()
	a.monitor(ctx)
	<-supDone
	return nil
}

// prepare runs the steps that come before the supervisor. It returns an
// error only when ctx is cancelled.
func (a *Agent) prepare(ctx context.Context) error {
	if err := a.retry(ctx, errIdentity, "identities", a.steps.Identities); err != nil {
		return err
	}
	if err := a.waitStore(ctx); err != nil {
		return err
	}
	a.update(func(s *agentstate.State) { s.Phase = agentstate.PhaseSeeding })
	if err := a.retry(ctx, errSeed, "seed", a.steps.Seed); err != nil {
		return err
	}
	a.update(func(s *agentstate.State) { s.Seeded = true; s.Phase = agentstate.PhaseStarting })
	return nil
}

// retry runs f until it succeeds, pausing RetryInterval between attempts.
func (a *Agent) retry(ctx context.Context, src, what string, f func(context.Context) error) error {
	for {
		err := f(ctx)
		if err == nil {
			a.clearErr(src)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.setErr(src, fmt.Sprintf("%s failed: %v", what, err))
		select {
		case <-a.after(a.cfg.RetryInterval):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// waitStore waits until the Dolt port accepts a connection. It runs once,
// before the supervisor starts, and never again: no probe depends on the
// store afterwards.
func (a *Agent) waitStore(ctx context.Context) error {
	addr := net.JoinHostPort(a.cfg.DoltHost, fmt.Sprint(a.cfg.DoltPort))
	for {
		a.storeDials.Add(1)
		if err := a.dial(ctx, addr); err == nil {
			a.clearErr(errStore)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.setErr(errStore, "waiting for the Dolt server to accept connections")
		select {
		case <-a.after(a.cfg.PollInterval):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// monitor polls gc until ctx is done.
func (a *Agent) monitor(ctx context.Context) {
	t := time.NewTicker(a.cfg.PollInterval)
	defer t.Stop()
	for {
		a.poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// poll asks gc how it is and registers the city when it is missing.
func (a *Agent) poll(ctx context.Context) {
	a.mu.Lock()
	running := a.sup != nil
	a.mu.Unlock()
	if !running {
		a.update(func(s *agentstate.State) { s.CityOpen, s.Registered = false, false })
		return
	}
	version, err := a.gc.Health(ctx)
	if err != nil {
		a.update(func(s *agentstate.State) { s.CityOpen = false })
		return
	}
	a.mu.Lock()
	a.lastOK = a.now()
	a.mu.Unlock()
	// The child answers, so it holds the place: whatever was said about a
	// foreign supervisor (notably "does not stop", left by the reclaim that
	// came just before this child started) is over. reclaim only runs while the
	// child is not running, so nothing else would take that message away.
	a.clearErr(errForeign)
	a.update(func(s *agentstate.State) {
		if version != "" {
			s.GCVersion = version
		}
	})

	cities, err := a.gc.Cities(ctx)
	if err != nil {
		return
	}
	listed := false
	cityErr := ""
	for _, c := range cities {
		if c.Name == a.cfg.CityName {
			listed = true
			cityErr = c.Error
		}
	}
	if listed {
		a.everListed, a.missing = true, 0
		a.clearErr(errRegister)
	} else {
		a.missing++
		if !a.everListed || a.missing >= registrationDropPolls {
			a.startRegister()
		}
	}
	open := false
	if listed {
		open, _ = a.gc.CityOpen(ctx, a.cfg.CityName)
	}
	a.publishCityError(listed && !open, cityErr)
	a.update(func(s *agentstate.State) {
		s.Registered = listed
		s.CityOpen = open
		if open {
			s.Phase = agentstate.PhaseOpen
		} else if s.Seeded {
			s.Phase = agentstate.PhaseStarting
		}
	})
}

// publishCityError puts the reason gc gives for a city it lists but cannot open
// into LastError, and takes it out as soon as it no longer applies: the city
// opened, gc no longer lists it, or gc no longer carries an error for it. It
// is logged once per message, not at each poll.
func (a *Agent) publishCityError(failing bool, raw string) {
	text := ""
	if failing {
		text = cityErrorText(raw)
	}
	if text == "" {
		a.clearErr(errCity)
		return
	}
	msg := "the city does not open: " + text
	a.mu.Lock()
	same := a.errSrc == errCity && a.state.LastError == msg
	a.mu.Unlock()
	if !same {
		a.setErr(errCity, msg)
	}
}

// startRegister starts a gc register unless one is in flight or gc is not
// running. gc register starts a supervisor of its own, detached, when it finds
// none, so it must never run, or go on running, without the agent's child:
// it runs under the context of that child's run, which is cancelled as soon
// as the child exits or is being stopped. The check and the WaitGroup's Add are
// made under the lock that superviseGC takes to mark the child gone, so that
// its Wait never misses a register that was just started.
func (a *Agent) startRegister() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sup == nil || a.supRun == nil || a.supRun.Err() != nil {
		return
	}
	if !a.regBusy.CompareAndSwap(false, true) {
		return
	}
	a.regWG.Add(1)
	go func(ctx context.Context) {
		defer a.regWG.Done()
		a.register(ctx)
	}(a.supRun)
}

// register runs one attempt, then waits RetryInterval before another may
// start. The decision that the city is registered is never taken from the
// exit code: a gc that refuses the final HOME check still wrote the registry.
func (a *Agent) register(ctx context.Context) {
	defer func() {
		select {
		case <-a.after(a.cfg.RetryInterval):
		case <-ctx.Done():
		}
		a.regBusy.Store(false)
	}()
	if err := a.steps.Register(ctx); err != nil && ctx.Err() == nil {
		a.setErr(errRegister, fmt.Sprintf("register failed: %v", err))
	}
}
