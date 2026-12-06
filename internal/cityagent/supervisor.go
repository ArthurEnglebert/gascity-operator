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

// blockedStart is how long a gc supervisor run that exits with code 1 may have
// lived, with a foreign one found afterwards, to be taken for a start that
// the foreign one blocked rather than for a supervisor that ran and died.
const blockedStart = 10 * time.Second

// foreignKillWait is how long the agent waits, after SIGKILL, for a foreign
// supervisor to be gone.
const foreignKillWait = 5 * time.Second

// blockedByForeign tells whether a gc supervisor run that just exited never
// had the place: it exited with code 1 (what gc does when another supervisor
// holds the socket) soon after its start, and a foreign one was found. Such a
// start is not a supervisor that ran and died, so the start after it is not a
// restart. A supervisor that was stopped by a signal (code 0 after SIGTERM, or
// 128 plus the signal) did run, even when a foreign one appeared during its
// stop: that one is a restart.
func blockedByForeign(code int, uptime time.Duration, foreign int) bool {
	return foreign > 0 && code == 1 && uptime < blockedStart
}

// superviseGC runs `gc supervisor run` and starts it again whenever it exits,
// pausing longer each time up to BackoffMax. On ctx.Done it forwards SIGTERM
// to gc, waits StopTimeout for it to exit, then kills it.
//
// The agent's child is the only gc supervisor run of the Pod. A gc register
// that is running when the child exits can start another one, detached
// (see startRegister); and so can any gc command that finds no supervisor. So
// before every start, and as soon as the child exits, whatever gc supervisor
// run is still below the agent is stopped (see reclaim).
func (a *Agent) superviseGC(ctx context.Context) {
	var pause time.Duration
	countNext := false // the next start is a restart: the last child ran and exited
	for {
		a.reclaim(ctx)
		if ctx.Err() != nil {
			return
		}
		proc, err := a.procs.Start(Spec{
			Path: a.cfg.GCBin,
			Args: []string{a.cfg.GCBin, "supervisor", "run"},
		}, os.Stdout, os.Stderr)
		started := a.now()
		if err != nil {
			a.setErr(errGC, "could not start gc supervisor run")
			a.logf("start gc: %v", err)
		} else {
			runCtx, cancelRun := context.WithCancel(ctx)
			a.mu.Lock()
			a.sup, a.supSince, a.supRun = proc, started, runCtx
			a.mu.Unlock()
			restart := countNext
			countNext = false
			a.update(func(s *agentstate.State) {
				s.SupervisorRunning = true
				s.SupervisorPID = int32(proc.Pid)
				if restart {
					s.SupervisorRestarts++
				}
			})
			a.clearErr(errGC)

			select {
			case <-proc.Done():
				a.endRun(cancelRun)
				a.update(func(s *agentstate.State) {
					s.SupervisorRunning, s.SupervisorPID, s.CityOpen, s.Registered = false, 0, false, false
				})
				code := proc.ExitCode()
				countNext = !blockedByForeign(code, a.now().Sub(started), a.reclaim(ctx))
				a.setErr(errGC, "gc supervisor run exited: "+exitText(code))
			case <-ctx.Done():
				a.endRun(cancelRun)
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

// endRun marks the child gone or going, cancels the gc register that runs for
// it, and waits for that register to be over, so that nothing it started is
// still being started when the caller looks for it.
func (a *Agent) endRun(cancelRun context.CancelFunc) {
	a.mu.Lock()
	a.sup, a.supRun = nil, nil
	cancelRun()
	a.mu.Unlock()
	a.regWG.Wait()
}

// foreign lists the gc supervisor run processes below the agent: the children
// the agent adopted as PID 1 (or as a subreaper), which are not the ones it
// started and waits for. A gc supervisor run of another parent is not the
// agent's to touch.
func (a *Agent) foreign() []ProcInfo {
	list, err := a.table.List()
	if err != nil {
		a.logf("looking for another gc supervisor run: %v", err)
		return nil
	}
	self := os.Getpid()
	var out []ProcInfo
	for _, p := range list {
		if p.PPid == self && isSupervisorRun(p.Args, a.cfg.GCBin) {
			out = append(out, p)
		}
	}
	return out
}

// reclaim stops every foreign gc supervisor run: SIGTERM, StopTimeout of
// grace, then SIGKILL. It returns how many it found. It is called when the
// agent's child is not running, and does nothing, without a signal, when
// there is none. While it works, LastError says so, and it stops saying so
// as soon as a call finds nothing.
func (a *Agent) reclaim(ctx context.Context) int {
	found := a.foreign()
	if len(found) == 0 {
		// A "does not stop" left by an earlier call ends here: nothing holds the
		// place any more, and nothing else would take the message away.
		a.clearErr(errForeign)
		return 0
	}
	a.setErr(errForeign, "another gc supervisor run holds the place: stopping it")
	for _, p := range found {
		a.logf("stopping a gc supervisor run that is not the agent's (PID %d): SIGTERM", p.Pid)
		_ = a.table.Signal(p.Pid, syscall.SIGTERM)
	}
	if a.waitGone(ctx, found, a.cfg.StopTimeout) {
		a.clearErr(errForeign)
		return len(found)
	}
	for _, p := range a.stillThere(found) {
		a.logf("PID %d did not stop in %s: killing it", p.Pid, a.cfg.StopTimeout)
		_ = a.table.Signal(p.Pid, syscall.SIGKILL)
	}
	if a.waitGone(ctx, found, a.killWait) {
		a.clearErr(errForeign)
	} else if ctx.Err() == nil {
		a.setErr(errForeign, "another gc supervisor run holds the place and does not stop")
	}
	return len(found)
}

// stillThere returns those of procs that are still listed, with the same
// command line (a PID reused by something else is not the same process).
func (a *Agent) stillThere(procs []ProcInfo) []ProcInfo {
	list, err := a.table.List()
	if err != nil {
		return nil
	}
	var out []ProcInfo
	for _, p := range procs {
		for _, q := range list {
			if q.Pid == p.Pid && isSupervisorRun(q.Args, a.cfg.GCBin) {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// waitGone waits until none of procs is left, for at most limit.
func (a *Agent) waitGone(ctx context.Context, procs []ProcInfo, limit time.Duration) bool {
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if len(a.stillThere(procs)) == 0 {
			return true
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			return len(a.stillThere(procs)) == 0
		case <-ctx.Done():
			return false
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
	a.update(func(s *agentstate.State) { s.SupervisorRunning, s.SupervisorPID = false, 0 })
}

func exitText(code int) string {
	if code > 128 {
		return "killed by signal " + strconv.Itoa(code-128)
	}
	return "code " + strconv.Itoa(code)
}
