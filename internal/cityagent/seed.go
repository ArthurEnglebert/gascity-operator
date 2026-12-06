package cityagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The seeded marker lives in StateDir, outside gc's own directory (GC_HOME),
// because gc owns that one. Its presence means: the city directory was
// created completely, never touch it again.
func (s *cmdSteps) markerPath() string { return filepath.Join(s.cfg.StateDir, "seeded") }

func (s *cmdSteps) writeMarker() error {
	if err := os.MkdirAll(s.cfg.StateDir, 0o755); err != nil {
		return fmt.Errorf("cannot create the agent's state directory")
	}
	if err := os.WriteFile(s.markerPath(), []byte("seeded\n"), 0o644); err != nil {
		return fmt.Errorf("cannot write the seeded marker")
	}
	return nil
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// Seed creates the city directory, once.
//
//   - source=existing: the directory must already hold city.toml and .gc/.
//     Nothing in it is ever touched or deleted.
//   - source=git: the repository is cloned shallowly into a scratch directory
//     and `gc init --from` builds the city directory from it. Without the
//     marker, whatever is in the city directory is the debris of an
//     interrupted seed (only the agent writes there) and is removed first.
func (s *cmdSteps) Seed(ctx context.Context) error {
	if exists(s.markerPath()) {
		s.logf("already seeded: leaving %s alone", s.cfg.CityDir)
		return nil
	}
	if s.cfg.Source == SourceExisting {
		if !exists(filepath.Join(s.cfg.CityDir, "city.toml")) || !exists(filepath.Join(s.cfg.CityDir, ".gc")) {
			return errors.New("source.existing: the city directory has no city.toml and .gc to adopt")
		}
		s.logf("adopting the existing city directory %s", s.cfg.CityDir)
		return s.writeMarker()
	}
	return s.seedFromGit(ctx)
}

func (s *cmdSteps) seedFromGit(ctx context.Context) error {
	if err := emptyDir(s.cfg.CityDir); err != nil {
		return fmt.Errorf("cannot clear the debris of an interrupted seed")
	}
	if err := os.RemoveAll(s.cfg.SeedTmpDir); err != nil {
		return fmt.Errorf("cannot clear the scratch directory")
	}
	if err := os.MkdirAll(s.cfg.SeedTmpDir, 0o755); err != nil {
		return fmt.Errorf("cannot create the scratch directory")
	}
	defer os.RemoveAll(s.cfg.SeedTmpDir)
	clone := filepath.Join(s.cfg.SeedTmpDir, "repo")

	args := []string{s.cfg.GitBin}
	if s.cfg.GitCredentials != "" {
		self, err := os.Executable()
		if err != nil {
			return errors.New("cannot find the agent's own path for the git credential helper")
		}
		// The first, empty value resets any helper configured elsewhere.
		args = append(args,
			"-c", "credential.helper=",
			"-c", "credential.helper=!"+shellQuote(self)+" git-credential --dir "+shellQuote(s.cfg.GitCredentials),
		)
	}
	args = append(args, "clone", "--depth", "1", "--branch", s.cfg.GitRef, "--", s.cfg.GitURL, clone)
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if err := s.must(ctx, s.cfg.CloneTimeout, "git clone", Spec{Path: s.cfg.GitBin, Args: args, Env: env}); err != nil {
		return err
	}

	src := clone
	if p := filepath.Clean(s.cfg.GitPath); s.cfg.GitPath != "" && p != "." {
		src = filepath.Join(clone, p)
	}
	if rel, err := filepath.Rel(clone, src); err != nil || strings.HasPrefix(rel, "..") {
		return errors.New("the git path points outside the repository")
	}
	if !exists(filepath.Join(src, "city.toml")) {
		return errors.New("the repository has no city.toml at the given path")
	}

	// A clone left by an interrupted run is gone with the scratch directory;
	// the city directory was emptied above, so gc init starts from nothing.
	init := []string{
		s.cfg.GCBin, "init", "--from", src, s.cfg.CityDir,
		"--name", s.cfg.CityName,
		"--skip-provider-readiness", "--no-start",
		"--beads-target", "external", "--beads-transport", "direct",
		"--dolt-host", s.cfg.DoltHost, "--dolt-port", fmt.Sprint(s.cfg.DoltPort),
		"--dolt-database", s.cfg.DoltDatabase,
	}
	if err := s.must(ctx, s.cfg.InitTimeout, "gc init", Spec{Path: s.cfg.GCBin, Args: init}); err != nil {
		return err
	}
	return s.writeMarker()
}

// emptyDir removes everything inside dir, and the directory itself stays. A
// missing directory is fine.
func emptyDir(dir string) error {
	if dir == "" || dir == "/" || filepath.Dir(dir) == dir {
		return errors.New("refusing to empty " + dir)
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// shellQuote quotes s for a POSIX shell, which is how git runs a helper
// whose command starts with "!".
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
