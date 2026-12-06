package cityagent

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
)

const quickLimit = 30 * time.Second

// cmdSteps are the real steps: they run git, dolt, bd and gc.
type cmdSteps struct {
	cfg   Config
	procs *Procs
	logf  func(format string, args ...any)
}

// NewAgent returns an agent that runs the real steps.
func NewAgent(cfg Config) *Agent {
	a := New(cfg, nil)
	a.steps = &cmdSteps{cfg: cfg, procs: a.procs, logf: a.logf}
	return a
}

// run runs a command with a limit, logs what it printed (with URL
// credentials removed) and returns its outcome.
func (s *cmdSteps) run(ctx context.Context, limit time.Duration, name string, spec Spec) (Result, error) {
	res, err := s.procs.Run(ctx, limit, spec)
	if err != nil {
		s.logf("%s: could not start: %v", name, err)
		return res, fmt.Errorf("%s could not be started", name)
	}
	if out := strings.TrimSpace(ScrubURLs(res.Output)); out != "" {
		s.logf("%s output:\n%s", name, out)
	}
	return res, nil
}

// must runs a command that has to succeed.
func (s *cmdSteps) must(ctx context.Context, limit time.Duration, name string, spec Spec) error {
	res, err := s.run(ctx, limit, name, spec)
	if err != nil {
		return err
	}
	if res.TimedOut || res.ExitCode != 0 {
		return fmt.Errorf("%s", describeResult(name, res, limit))
	}
	return nil
}

// Identities sets the identities git and Dolt commit with, and silences bd's
// usage statistics. Every command is idempotent. Without a Dolt identity, gc
// refuses to start ("Missing Dolt config").
func (s *cmdSteps) Identities(ctx context.Context) error {
	// HOME is on the volume and does not exist on a fresh one; git, dolt and
	// gc all write there.
	if home := os.Getenv("HOME"); home != "" {
		if err := os.MkdirAll(home, 0o755); err != nil {
			return fmt.Errorf("cannot create the home directory")
		}
	}
	git := func(args ...string) Spec {
		return Spec{Path: s.cfg.GitBin, Args: append([]string{s.cfg.GitBin, "config", "--global"}, args...)}
	}
	for _, a := range [][]string{
		{"user.name", s.cfg.IdentityName},
		{"user.email", s.cfg.IdentityEmail},
		{"--replace-all", "safe.directory", "*"},
	} {
		if err := s.must(ctx, quickLimit, "git config", git(a...)); err != nil {
			return err
		}
	}
	for _, kv := range [][2]string{{"user.name", s.cfg.IdentityName}, {"user.email", s.cfg.IdentityEmail}} {
		if err := s.doltConfig(ctx, kv[0], kv[1]); err != nil {
			return err
		}
	}
	// Best effort: a failure here changes nothing for the city.
	if _, err := s.run(ctx, quickLimit, "bd metrics off", Spec{Path: s.cfg.BdBin, Args: []string{s.cfg.BdBin, "metrics", "off"}}); err != nil {
		s.logf("bd metrics off skipped: %v", err)
	}
	return nil
}

// doltConfig sets a global Dolt setting unless it already has that value.
func (s *cmdSteps) doltConfig(ctx context.Context, key, value string) error {
	res, err := s.procs.Run(ctx, quickLimit, Spec{Path: s.cfg.DoltBin, Args: []string{s.cfg.DoltBin, "config", "--global", "--get", key}})
	if err == nil && !res.TimedOut && res.ExitCode == 0 && strings.TrimSpace(res.Output) == value {
		return nil
	}
	return s.must(ctx, quickLimit, "dolt config", Spec{Path: s.cfg.DoltBin, Args: []string{s.cfg.DoltBin, "config", "--global", "--add", key, value}})
}
