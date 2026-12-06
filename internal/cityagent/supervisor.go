package cityagent

import (
	"context"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/gastownhall/gascity-operator/internal/agentstate"
)

// nextBackoff doubles the pause before restarting gc, between min and max.
func nextBackoff(cur, min, max time.Duration) time.Duration {
	if cur < min {
		return min
	}
	cur *= 2
	if cur > max {
		return max
	}
	return cur
}

// healthyRun is how long gc must stay up for the restart pause to start over.
const healthyRun = time.Minute

// superviseGC runs `gc supervisor run` and starts it again whenever it exits,
// pausing longer each time up to BackoffMax. On ctx.Done it forwards SIGTERM
// to gc, waits StopTimeout for it to exit, then kills it.
func (a *Agent) superviseGC(ctx context.Context) {
	var pause time.Duration
	first := true
	for {
		proc, err := a.procs.Start(Spec{
			Path: a.cfg.GCBin,
			Args: []string{a.cfg.GCBin, "supervisor", "run"},
		}, os.Stdout, os.Stderr)
		started := a.now()
		if err != nil {
			a.setErr(errGC, "could not start gc supervisor run")
			a.logf("start gc: %v", err)
		} else {
			a.mu.Lock()
			a.sup, a.supSince = proc, started
			a.mu.Unlock()
			a.update(func(s *agentstate.State) { s.SupervisorRunning = true })
			if !first {
				a.update(func(s *agentstate.State) { s.SupervisorRestarts++ })
			}
			first = false
			a.clearErr(errGC)

			select {
			case <-proc.Done():
				a.mu.Lock()
				a.sup = nil
				a.mu.Unlock()
				a.update(func(s *agentstate.State) {
					s.SupervisorRunning, s.CityOpen, s.Registered = false, false, false
				})
				a.setErr(errGC, "gc supervisor run exited: "+exitText(proc.ExitCode()))
			case <-ctx.Done():
				a.stopGC(proc)
				return
			}
			if a.now().Sub(started) >= healthyRun {
				pause = 0
			}
		}
		pause = nextBackoff(pause, a.cfg.BackoffMin, a.cfg.BackoffMax)
		select {
		case <-a.after(pause):
		case <-ctx.Done():
			return
		}
	}
}

// stopGC forwards SIGTERM and waits for gc to exit, killing it at the limit.
func (a *Agent) stopGC(proc *Proc) {
	a.logf("stopping gc: forwarding SIGTERM")
	_ = proc.Signal(syscall.SIGTERM)
	select {
	case <-proc.Done():
	case <-time.After(a.cfg.StopTimeout):
		a.logf("gc did not stop in %s: killing it", a.cfg.StopTimeout)
		_ = proc.Signal(syscall.SIGKILL)
		<-proc.Done()
	}
	a.mu.Lock()
	a.sup = nil
	a.mu.Unlock()
	a.update(func(s *agentstate.State) { s.SupervisorRunning = false })
}

func exitText(code int) string {
	if code > 128 {
		return "killed by signal " + strconv.Itoa(code-128)
	}
	return "code " + strconv.Itoa(code)
}
