package cityagent

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The fake gc is the test binary itself, started again with FAKE_GC=1. It
// stands in for gc (and, from the next commit, for git): a shell script cannot
// serve HTTP without python3 or nc, which the build host may not have, and a
// re-executed test binary has no dependency at all. This is the pattern of the
// standard library's helper processes.
//
// The fake is driven by environment variables:
//
//	FAKE_GC_DIR         a directory where it writes its witnesses: calls (one line
//	                    per run), runs, pid, term, health-hits; and where the test
//	                    creates "registered" to make the city appear
//	FAKE_GC_ADDR        address `supervisor run` listens on
//	FAKE_GC_CITY        the city name it lists once "registered" exists
//	FAKE_GC_VERSION     the version /health reports (default v9.9.9)
//	FAKE_GC_OPEN_MS     milliseconds after "registered" until the city route is 200
//	FAKE_GC_EXIT_MS     exit with code 3 after this long ...
//	FAKE_GC_EXIT_RUNS   ... during the first N runs only
//	FAKE_GC_IGNORE_TERM ignore SIGTERM
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_GC") == "1" {
		os.Exit(fakeMain(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func fakeMain(args []string) int {
	dir := os.Getenv("FAKE_GC_DIR")
	if dir != "" && len(args) > 0 {
		f, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintln(f, strings.Join(args, " "))
			f.Close()
		}
	}
	if len(args) == 0 {
		return 2
	}
	switch args[0] {
	case "supervisor":
		return fakeSupervisor(dir)
	case "exit1":
		return 1
	case "orphan":
		// Start a grandchild and leave without waiting for it: the grandchild
		// is orphaned and goes to the nearest subreaper.
		c := exec.Command(os.Args[0], "sleeper")
		c.Env = os.Environ()
		if err := c.Start(); err != nil {
			return 2
		}
		fmt.Println(c.Process.Pid)
		return 0
	case "sleeper":
		time.Sleep(400 * time.Millisecond)
		return 0
	}
	return 2
}

func envInt(name string) int {
	n, _ := strconv.Atoi(os.Getenv(name))
	return n
}

func fakeSupervisor(dir string) int {
	runs := 1
	if b, err := os.ReadFile(filepath.Join(dir, "runs")); err == nil {
		n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		runs = n + 1
	}
	_ = os.WriteFile(filepath.Join(dir, "runs"), []byte(strconv.Itoa(runs)), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)

	version := os.Getenv("FAKE_GC_VERSION")
	if version == "" {
		version = "v9.9.9"
	}
	city := os.Getenv("FAKE_GC_CITY")
	registeredAt := func() (time.Time, bool) {
		st, err := os.Stat(filepath.Join(dir, "registered"))
		if err != nil {
			return time.Time{}, false
		}
		return st.ModTime(), true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if f, err := os.OpenFile(filepath.Join(dir, "health-hits"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			f.WriteString("x")
			f.Close()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "version": version})
	})
	mux.HandleFunc("GET /v0/cities", func(w http.ResponseWriter, r *http.Request) {
		items := []map[string]any{}
		if _, ok := registeredAt(); ok {
			items = append(items, map[string]any{"name": city, "running": true})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "total": len(items)})
	})
	mux.HandleFunc("GET /v0/city/{name}/health", func(w http.ResponseWriter, r *http.Request) {
		at, ok := registeredAt()
		if !ok || r.PathValue("name") != city || time.Since(at) < time.Duration(envInt("FAKE_GC_OPEN_MS"))*time.Millisecond {
			http.Error(w, `{"title":"Not Found"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "version": version, "city": city})
	})
	go func() { _ = http.ListenAndServe(os.Getenv("FAKE_GC_ADDR"), mux) }()

	if ms := envInt("FAKE_GC_EXIT_MS"); ms > 0 && runs <= envInt("FAKE_GC_EXIT_RUNS") {
		time.AfterFunc(time.Duration(ms)*time.Millisecond, func() { os.Exit(3) })
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	for range sig {
		if os.Getenv("FAKE_GC_IGNORE_TERM") == "1" {
			continue
		}
		_ = os.WriteFile(filepath.Join(dir, "term"), []byte("1"), 0o644)
		return 0
	}
	return 0
}

// freeAddr returns a loopback address that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

// fakeEnv points the agent's children at the fake, and returns the directory
// of its witnesses.
func fakeEnv(t *testing.T, addr, city string, extra map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("FAKE_GC", "1")
	t.Setenv("FAKE_GC_DIR", dir)
	t.Setenv("FAKE_GC_ADDR", addr)
	t.Setenv("FAKE_GC_CITY", city)
	for k, v := range extra {
		t.Setenv(k, v)
	}
	return dir
}

func readFile(dir, name string) string {
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return string(b)
}

func countLines(dir, name, prefix string) int {
	n := 0
	for _, l := range strings.Split(readFile(dir, name), "\n") {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

func eventually(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", within, what)
}
