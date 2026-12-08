package cityagent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// stepsEnv is a real cmdSteps wired to the fake binaries, with a log.
type stepsEnv struct {
	t     *testing.T
	cfg   Config
	dir   string // the fake's witnesses
	steps *cmdSteps
	procs *Procs

	mu  sync.Mutex
	log bytes.Buffer
}

// fakeBins makes git, dolt, bd and gc symlinks to the test binary: the fake
// decides who it plays from the name it was started under.
func fakeBins(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, n := range []string{"git", "dolt", "bd", "gc"} {
		if err := os.Symlink(self, filepath.Join(bin, n)); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

func newStepsEnv(t *testing.T, env map[string]string) *stepsEnv {
	t.Helper()
	bin := fakeBins(t)
	root := t.TempDir()
	cfg := DefaultConfig()
	cfg.CityName = testCity
	cfg.CityDir = filepath.Join(root, "cities", testCity)
	cfg.Source = SourceGit
	cfg.GitURL = "https://git.example.com/team/example-city.git"
	cfg.GitRef = "main"
	cfg.SeedTmpDir = filepath.Join(root, "seed-tmp")
	cfg.StateDir = filepath.Join(root, "state", "city-agent")
	cfg.DoltHost, cfg.DoltPort, cfg.DoltDatabase = "dolt.example.svc", 3307, "example_city"
	cfg.GitBin, cfg.DoltBin, cfg.BdBin, cfg.GCBin = filepath.Join(bin, "git"), filepath.Join(bin, "dolt"), filepath.Join(bin, "bd"), filepath.Join(bin, "gc")
	cfg.CloneTimeout, cfg.InitTimeout, cfg.RegisterTimeout = 10*time.Second, 10*time.Second, 10*time.Second

	dir := fakeEnv(t, "127.0.0.1:0", testCity, env)
	procs := NewProcs()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go procs.ReapLoop(ctx)
	e := &stepsEnv{t: t, cfg: cfg, dir: dir, procs: procs}
	e.steps = &cmdSteps{cfg: cfg, procs: procs, logf: func(f string, a ...any) {
		e.mu.Lock()
		defer e.mu.Unlock()
		fmt.Fprintf(&e.log, f+"\n", a...)
	}}
	return e
}

func (e *stepsEnv) logText() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.log.String()
}

func (e *stepsEnv) fresh() { // a new process of the agent on the same volume
	e.steps = &cmdSteps{cfg: e.cfg, procs: e.procs, logf: e.steps.logf}
}

func TestSeedOnce(t *testing.T) {
	e := newStepsEnv(t, nil)
	ctx := context.Background()
	if err := e.steps.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(e.cfg.StateDir, "seeded")) || !exists(filepath.Join(e.cfg.CityDir, "city.toml")) {
		t.Fatal("marker or city directory missing after the seed")
	}
	if countLines(e.dir, "calls", "git ") != 1 || countLines(e.dir, "calls", "gc init") != 1 {
		t.Fatalf("calls after the first seed:\n%s", readFile(e.dir, "calls"))
	}
	// The Pod restarts: a new agent, the same volume.
	e.fresh()
	if err := e.steps.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	if countLines(e.dir, "calls", "git ") != 1 || countLines(e.dir, "calls", "gc init") != 1 {
		t.Fatalf("the second run seeded again:\n%s", readFile(e.dir, "calls"))
	}
	if !strings.Contains(e.logText(), "already seeded") {
		t.Fatalf("the log does not say it is already seeded:\n%s", e.logText())
	}
}

func TestSeedPassesTheExpectedFlagsToGCInit(t *testing.T) {
	e := newStepsEnv(t, nil)
	if err := e.steps.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	var initLine string
	for _, l := range strings.Split(readFile(e.dir, "calls"), "\n") {
		if strings.HasPrefix(l, "gc init") {
			initLine = l
		}
	}
	for _, want := range []string{
		"--from " + filepath.Join(e.cfg.SeedTmpDir, "repo") + " " + e.cfg.CityDir,
		"--name example-city", "--skip-provider-readiness", "--no-start",
		"--beads-target external", "--beads-transport direct",
		"--dolt-host dolt.example.svc", "--dolt-port 3307", "--dolt-database example_city",
	} {
		if !strings.Contains(initLine, want) {
			t.Errorf("gc init line lacks %q:\n%s", want, initLine)
		}
	}
	if gitLine := firstWith(readFile(e.dir, "calls"), "git "); !strings.Contains(gitLine, "clone --depth 1 --branch main -- https://git.example.com/team/example-city.git") {
		t.Errorf("unexpected clone line: %s", gitLine)
	}
}

func firstWith(text, prefix string) string {
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

func TestSeedFromASubdirectory(t *testing.T) {
	e := newStepsEnv(t, nil)
	e.cfg.GitPath = "city"
	e.fresh()
	e.steps.cfg = e.cfg
	if err := e.steps.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(e.dir, "calls"), "--from "+filepath.Join(e.cfg.SeedTmpDir, "repo", "city")+" ") {
		t.Fatalf("gc init did not get the subdirectory:\n%s", readFile(e.dir, "calls"))
	}
	e.cfg.GitPath = "missing"
	e.steps.cfg = e.cfg
	_ = os.Remove(filepath.Join(e.cfg.StateDir, "seeded"))
	err := e.steps.Seed(context.Background())
	if err == nil || err.Error() != "the repository has no city.toml at the given path" {
		t.Fatalf("err = %v", err)
	}
}

func TestSeedInterruptedIsRedone(t *testing.T) {
	e := newStepsEnv(t, map[string]string{"FAKE_GC_INIT_FAIL": "1"})
	ctx := context.Background()
	// First attempt: gc init dies half-way and leaves a file behind.
	if err := e.steps.Seed(ctx); err == nil {
		t.Fatal("the seed must fail when gc init fails")
	}
	if exists(filepath.Join(e.cfg.StateDir, "seeded")) {
		t.Fatal("no marker may be written after a failed seed")
	}
	if !exists(filepath.Join(e.cfg.CityDir, "half-written")) {
		t.Fatal("test setup: the fake should have left debris")
	}
	// Second attempt works: the debris is removed first.
	t.Setenv("FAKE_GC_INIT_FAIL", "0")
	e.fresh()
	if err := e.steps.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(e.cfg.CityDir, "half-written")) {
		t.Fatal("the debris of the interrupted seed is still there")
	}
	if !exists(filepath.Join(e.cfg.StateDir, "seeded")) {
		t.Fatal("no marker after the successful retry")
	}
}

func TestSeedExistingNeverDeletes(t *testing.T) {
	e := newStepsEnv(t, nil)
	e.cfg.Source = SourceExisting
	e.fresh()
	ctx := context.Background()
	if err := os.MkdirAll(e.cfg.CityDir, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(e.cfg.CityDir, "precious.txt")
	if err := os.WriteFile(keep, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := e.steps.Seed(ctx)
	if err == nil || !strings.Contains(err.Error(), "no city.toml and .gc") {
		t.Fatalf("err = %v", err)
	}
	if !exists(keep) {
		t.Fatal("source.existing deleted a file")
	}
	// Once the directory is a city, it is adopted untouched.
	_ = os.WriteFile(filepath.Join(e.cfg.CityDir, "city.toml"), nil, 0o644)
	_ = os.MkdirAll(filepath.Join(e.cfg.CityDir, ".gc"), 0o755)
	if err := e.steps.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	if !exists(keep) || !exists(filepath.Join(e.cfg.StateDir, "seeded")) {
		t.Fatal("adoption touched the directory or forgot the marker")
	}
	if strings.Contains(readFile(e.dir, "calls"), "clone") || strings.Contains(readFile(e.dir, "calls"), "gc init") {
		t.Fatalf("source.existing ran git or gc init:\n%s", readFile(e.dir, "calls"))
	}
}

func TestSeedFailureIsComposedAndTheOutputGoesToTheLog(t *testing.T) {
	e := newStepsEnv(t, map[string]string{"FAKE_GIT_FAIL": "1"})
	err := e.steps.Seed(context.Background())
	if err == nil || err.Error() != "git clone exited with code 128" {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), "403") {
		t.Fatalf("the error carries command output: %v", err)
	}
	log := e.logText()
	if !strings.Contains(log, "returned error: 403") {
		t.Fatalf("the output did not reach the log:\n%s", log)
	}
	if strings.Contains(log, "s3cr3t-token") || strings.Contains(log, "oauth2") {
		t.Fatalf("the log carries a credential:\n%s", log)
	}
}

func TestCloneTimeout(t *testing.T) {
	e := newStepsEnv(t, map[string]string{"FAKE_GIT_HANG": "1"})
	e.cfg.CloneTimeout = 300 * time.Millisecond
	e.steps.cfg = e.cfg
	begin := time.Now()
	err := e.steps.Seed(context.Background())
	if err == nil || err.Error() != "git clone timed out after 300ms" {
		t.Fatalf("err = %v", err)
	}
	if time.Since(begin) > 5*time.Second {
		t.Fatalf("took %s", time.Since(begin))
	}
}

func TestCloneUsesTheCredentialHelperOnlyWhenGiven(t *testing.T) {
	e := newStepsEnv(t, nil)
	if err := e.steps.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readFile(e.dir, "calls"), "credential.helper") {
		t.Fatal("a helper was configured without credentials")
	}
	_ = os.Remove(filepath.Join(e.cfg.StateDir, "seeded"))
	e.cfg.GitCredentials = "/secrets/git"
	e.steps.cfg = e.cfg
	if err := e.steps.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	line := ""
	for _, l := range strings.Split(readFile(e.dir, "calls"), "\n") {
		if strings.Contains(l, "credential.helper") {
			line = l
		}
	}
	if !strings.Contains(line, "-c credential.helper= -c credential.helper=!'") || !strings.Contains(line, "git-credential --dir '/secrets/git'") {
		t.Fatalf("unexpected helper configuration: %q", line)
	}
	if strings.Contains(line, "password") {
		t.Fatalf("the command line carries a secret: %q", line)
	}
}

func TestGitCredential(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "username"), []byte("oauth2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "password"), []byte("tok-en\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	GitCredential(dir, "get", &out)
	if out.String() != "username=oauth2\npassword=tok-en\n" {
		t.Fatalf("get printed %q", out.String())
	}
	for _, op := range []string{"store", "erase", ""} {
		out.Reset()
		GitCredential(dir, op, &out)
		if out.Len() != 0 {
			t.Fatalf("%q printed %q", op, out.String())
		}
	}
	out.Reset()
	GitCredential(filepath.Join(dir, "absent"), "get", &out)
	if out.Len() != 0 {
		t.Fatalf("a missing directory printed %q", out.String())
	}
	_ = os.Remove(filepath.Join(dir, "password"))
	GitCredential(dir, "get", &out)
	if out.Len() != 0 {
		t.Fatalf("a missing password printed %q", out.String())
	}
}

func TestIdentitiesAreIdempotent(t *testing.T) {
	e := newStepsEnv(t, map[string]string{"FAKE_BD_FAIL": "1"})
	ctx := context.Background()
	if err := e.steps.Identities(ctx); err != nil {
		t.Fatal(err)
	}
	calls := readFile(e.dir, "calls")
	for _, want := range []string{
		"git config --global user.name Gas City",
		"git config --global user.email gascity@localhost",
		"git config --global --replace-all safe.directory *",
		"dolt config --global --add user.name Gas City",
		"dolt config --global --add user.email gascity@localhost",
		"bd metrics off",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing call %q in:\n%s", want, calls)
		}
	}
	// A second run finds the Dolt values in place and does not add them again.
	if err := e.steps.Identities(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countLines(e.dir, "calls", "dolt config --global --add"); n != 2 {
		t.Fatalf("dolt config --add ran %d times, want 2", n)
	}
}

// With a real Agent: gc register fails with code 1 but the city is in the
// supervisor's list (the v1.5.1 case): the city is registered and no error is
// left behind.
func TestRegisterNonZeroExitTolerated(t *testing.T) {
	h := newHarness(t, map[string]string{"FAKE_GC_REGISTER_EXIT": "1"}, nil)
	bin := fakeBins(t)
	cfg := h.cfg
	cfg.GCBin = filepath.Join(bin, "gc")
	cfg.GitBin, cfg.DoltBin, cfg.BdBin = filepath.Join(bin, "git"), filepath.Join(bin, "dolt"), filepath.Join(bin, "bd")
	cfg.Source = SourceExisting
	cfg.CityDir = filepath.Join(t.TempDir(), testCity)
	cfg.RegisterTimeout = 10 * time.Second
	if err := os.MkdirAll(filepath.Join(cfg.CityDir, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.CityDir, "city.toml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	h.cfg = cfg
	h.a = NewAgent(cfg)
	h.a.logf = t.Logf
	h.start()

	eventually(t, "the city to be registered despite the exit code", 10*time.Second, func() bool { return h.state().Registered })
	eventually(t, "the register error to be cleared", 5*time.Second, func() bool { return h.state().LastError == "" })
	if countLines(h.dir, "calls", "gc register") < 1 {
		t.Fatal("gc register never ran")
	}
	eventually(t, "the city to open", 5*time.Second, func() bool { return h.status("/readyz") == 200 })
	if got := h.state().LastError; got != "" {
		t.Fatalf("LastError = %q", got)
	}
}

// A failed gc register says why: the last useful line of what gc printed, not
// only its exit code.
func TestRegisterErrorCarriesTheCause(t *testing.T) {
	for _, c := range []struct {
		name, output, want string
		absent             string
	}{
		{"the reason is the last line",
			"registering /gc/cities/example-city\nloading city.toml: parsing config: toml: line 334: expected value\n\n",
			"gc register exited with code 1: loading city.toml: parsing config: toml: line 334: expected value", ""},
		{"a rule after it is skipped", "gc: cannot register: city.toml is invalid\n----------\n", "gc register exited with code 1: gc: cannot register: city.toml is invalid", ""},
		{"credentials of a URL are removed", "fatal: cannot read https://user:s3cr3t-tok@git.example.com/x.git\n",
			"gc register exited with code 1: fatal: cannot read https://***@git.example.com/x.git", "s3cr3t-tok"},
		{"no output, no cause", "", "gc register exited with code 1", ""},
		{"colours are dropped", "\x1b[31merror:\x1b[0m the city is locked\n", "gc register exited with code 1: error: the city is locked", "\x1b"},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{"FAKE_GC_REGISTER_EXIT": "1"}
			if c.output != "" {
				env["FAKE_GC_REGISTER_OUTPUT"] = c.output
			}
			e := newStepsEnv(t, env)
			err := e.steps.Register(context.Background())
			if err == nil || err.Error() != c.want {
				t.Fatalf("Register() = %v\nwant %q", err, c.want)
			}
			if c.absent != "" && strings.Contains(err.Error(), c.absent) {
				t.Fatalf("the error holds %q: %v", c.absent, err)
			}
		})
	}

	// A register that succeeds is silent, whatever it printed.
	e := newStepsEnv(t, map[string]string{"FAKE_GC_REGISTER_OUTPUT": "warning: something\n"})
	if err := e.steps.Register(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestIdentitiesCreateHome(t *testing.T) {
	e := newStepsEnv(t, nil)
	home := filepath.Join(t.TempDir(), "gc", "home")
	t.Setenv("HOME", home)
	if err := e.steps.Identities(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !exists(home) {
		t.Fatal("HOME was not created")
	}
}
