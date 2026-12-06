package cityagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Why every child goes through Procs, and why nothing in this package calls
// os/exec's Wait.
//
// The agent is PID 1 of the container, so any process orphaned below it is
// reparented to the agent and becomes a zombie until somebody waits for it.
// The agent must reap those. A plain wait4(-1) loop would also steal the exit
// status of the children the agent itself waits for (exec.Cmd.Wait would then
// fail with ECHILD and the exit code would be lost).
//
// So there is exactly one waiter. Every child is started by Procs.Start while
// holding the same lock the reaper takes around each wait4(-1, WNOHANG); the
// reaper hands the status to the child it belongs to, and merely drops the
// status of a pid nobody started (an orphan). A child cannot be reaped before
// it is registered, because registration happens under the lock that Start
// holds across fork.

const maxCapturedOutput = 64 << 10

// Spec describes a process to start.
type Spec struct {
	Path string   // looked up in PATH when it has no slash
	Args []string // Args[0] is the program name; Path is added when empty
	Env  []string // nil means the agent's own environment
	Dir  string
}

// Proc is a child started through Procs.
type Proc struct {
	Pid    int
	done   chan struct{}
	status syscall.WaitStatus
}

// Done is closed once the child has exited and been reaped.
func (p *Proc) Done() <-chan struct{} { return p.done }

// ExitCode is valid after Done is closed. A child killed by a signal reports
// 128 plus the signal number, like a shell.
func (p *Proc) ExitCode() int {
	if p.status.Signaled() {
		return 128 + int(p.status.Signal())
	}
	return p.status.ExitStatus()
}

// Signal sends sig to the child if it is still running.
func (p *Proc) Signal(sig syscall.Signal) error {
	select {
	case <-p.done:
		return nil
	default:
	}
	return syscall.Kill(p.Pid, sig)
}

// Procs starts children and reaps every process below the agent.
type Procs struct {
	mu      sync.Mutex
	tracked map[int]*Proc
	orphans atomic.Int64
}

// NewProcs returns an empty Procs. Call ReapLoop for children to be reaped.
func NewProcs() *Procs { return &Procs{tracked: map[int]*Proc{}} }

// Orphans is how many unknown processes the reaper has collected.
func (p *Procs) Orphans() int64 { return p.orphans.Load() }

// Start forks and execs spec with stdout and stderr redirected to the given
// files (the null device when nil), and tracks the child.
func (p *Procs) Start(spec Spec, stdout, stderr *os.File) (*Proc, error) {
	path := spec.Path
	if path == "" && len(spec.Args) > 0 {
		path = spec.Args[0]
	}
	resolved, err := exec.LookPath(path)
	if err != nil {
		return nil, err
	}
	args := spec.Args
	if len(args) == 0 {
		args = []string{path}
	}
	env := spec.Env
	if env == nil {
		env = os.Environ()
	}
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer null.Close()
	if stdout == nil {
		stdout = null
	}
	if stderr == nil {
		stderr = null
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	pid, err := syscall.ForkExec(resolved, args, &syscall.ProcAttr{
		Dir:   spec.Dir,
		Env:   env,
		Files: []uintptr{null.Fd(), stdout.Fd(), stderr.Fd()},
	})
	if err != nil {
		return nil, err
	}
	pr := &Proc{Pid: pid, done: make(chan struct{})}
	p.tracked[pid] = pr
	return pr, nil
}

// reapOnce collects every child that has exited.
func (p *Procs) reapOnce() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil || pid <= 0 {
			return
		}
		if pr, ok := p.tracked[pid]; ok {
			pr.status = ws
			delete(p.tracked, pid)
			close(pr.done)
		} else {
			p.orphans.Add(1)
		}
	}
}

// ReapLoop reaps until ctx is done. SIGCHLD wakes it; a ticker covers
// signals that were coalesced.
func (p *Procs) ReapLoop(ctx context.Context) {
	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, syscall.SIGCHLD)
	defer signal.Stop(sigc)
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		p.reapOnce()
		select {
		case <-ctx.Done():
			return
		case <-sigc:
		case <-t.C:
		}
	}
}

// Result is what a bounded command left behind.
type Result struct {
	ExitCode int
	TimedOut bool
	// Output is the end of the combined stdout and stderr, at most 64 KiB. It
	// is for the container's log, never for /state.
	Output string
}

// Run runs spec with a time limit and collects its output. A command that
// exceeds the limit is killed and reported with TimedOut. An error is
// returned only when the command could not be started.
func (p *Procs) Run(ctx context.Context, limit time.Duration, spec Spec) (Result, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	pr, err := p.Start(spec, w, w)
	w.Close()
	if err != nil {
		r.Close()
		return Result{}, err
	}
	var buf tailBuffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(&buf, r)
	}()

	var res Result
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-pr.Done():
	case <-timer.C:
		res.TimedOut = true
		_ = pr.Signal(syscall.SIGKILL)
		<-pr.Done()
	case <-ctx.Done():
		_ = pr.Signal(syscall.SIGKILL)
		<-pr.Done()
	}
	// A grandchild that kept the pipe open must not hold us.
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		r.Close()
		<-readDone
	}
	r.Close()
	res.ExitCode = pr.ExitCode()
	res.Output = buf.String()
	return res, nil
}

// tailBuffer keeps the last maxCapturedOutput bytes written to it.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *tailBuffer) Write(d []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, d...)
	if len(b.buf) > maxCapturedOutput {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-maxCapturedOutput:]...)
	}
	return len(d), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(bytes.ToValidUTF8(b.buf, []byte("?")))
}

var urlUserinfoRE = regexp.MustCompile(`(?i)(https?://)[^/\s@]+@`)

// ScrubURLs removes the user and password of every URL in s. Command output
// goes to the container's log, and a git error can quote a URL with a token.
func ScrubURLs(s string) string {
	return urlUserinfoRE.ReplaceAllString(s, "${1}***@")
}

// describeResult composes a message from a command's outcome, without any of
// its output, which goes to the container's log.
func describeResult(name string, res Result, limit time.Duration) string {
	if res.TimedOut {
		return fmt.Sprintf("%s timed out after %s", name, limit)
	}
	return fmt.Sprintf("%s exited with code %d", name, res.ExitCode)
}
