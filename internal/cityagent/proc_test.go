package cityagent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func fakeSpec(args ...string) Spec {
	return Spec{Path: os.Args[0], Args: append([]string{os.Args[0]}, args...), Env: append(os.Environ(), "FAKE_GC=1")}
}

// An assistant that exits with 1 while the reaping loop is running must be
// seen to exit with exactly 1, every time. A naive wait4(-1) loop would steal
// the status and the caller would see ECHILD or a lost code.
func TestExitCodesSurviveTheReaper(t *testing.T) {
	procs := NewProcs()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go procs.ReapLoop(ctx)

	const workers, each = 4, 50 // 200 launches
	var wg sync.WaitGroup
	errs := make(chan string, workers*each)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				res, err := procs.Run(ctx, 10*time.Second, fakeSpec("exit1"))
				if err != nil {
					errs <- err.Error()
				} else if res.ExitCode != 1 || res.TimedOut {
					errs <- fmt.Sprintf("exit code %d, timed out %v", res.ExitCode, res.TimedOut)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func TestRunCapturesOutputAndTimesOut(t *testing.T) {
	procs := NewProcs()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go procs.ReapLoop(ctx)

	res, err := procs.Run(ctx, 10*time.Second, Spec{Path: "sh", Args: []string{"sh", "-c", "echo out; echo err >&2; exit 7"}})
	if err != nil || res.ExitCode != 7 || res.TimedOut {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Output, "out") || !strings.Contains(res.Output, "err") {
		t.Fatalf("output lost: %q", res.Output)
	}
	begin := time.Now()
	res, err = procs.Run(ctx, 200*time.Millisecond, Spec{Path: "sh", Args: []string{"sh", "-c", "sleep 30"}})
	if err != nil || !res.TimedOut {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if time.Since(begin) > 5*time.Second {
		t.Fatalf("the limit was not enforced: %s", time.Since(begin))
	}
	if _, err := procs.Run(ctx, time.Second, Spec{Path: "/nonexistent/program"}); err == nil {
		t.Fatal("starting a missing program must be an error")
	}
}

// A process orphaned below the agent goes to the agent, and must not stay a
// zombie. It is tested in a child process: the test process starts other
// children of its own and must not become a subreaper.
func TestReapsOrphans(t *testing.T) {
	if os.Getenv("CITYAGENT_REAP_HELPER") == "1" {
		reapHelper(t)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestReapsOrphans$", "-test.v")
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "FAKE_GC") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env, "CITYAGENT_REAP_HELPER=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the helper failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "REAPED-OK") {
		t.Fatalf("the helper did not report success:\n%s", out)
	}
}

func reapHelper(t *testing.T) {
	if err := BecomeSubreaper(); err != nil {
		t.Skip(err)
	}
	procs := NewProcs()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go procs.ReapLoop(ctx)

	res, err := procs.Run(ctx, 10*time.Second, fakeSpec("orphan"))
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("orphan maker: %+v %v", res, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(res.Output))
	if err != nil {
		t.Fatalf("no pid in %q", res.Output)
	}
	// The grandchild sleeps 400 ms, exits, and must then disappear entirely.
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			break // reaped
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d is still there: %s", pid, b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if procs.Orphans() < 1 {
		t.Fatalf("the reaper counted %d orphans, want at least 1", procs.Orphans())
	}
	fmt.Println("REAPED-OK")
}
