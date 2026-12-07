package cityagent

import (
	"context"
	"errors"
)

// Register runs `gc register` once, with a time limit. It does not decide
// whether the city is registered: the agent looks at /v0/cities for that.
//
// A non-zero exit does not mean the registry was not written. Before its last
// HOME check (the one the gc of v1.5.1 fails when HOME differs from the user
// home of /etc/passwd), gc register has already written the registry, and the
// supervisor re-reads it every ten seconds. So the error returned here is
// published, and cleared as soon as the city shows up on /v0/cities.
//
// The error carries the cause: the last useful line of gc's output, bounded
// and without the credentials of URLs (a configuration gc refuses says why
// there, "loading city.toml: parsing config: ..."). The rest of the output is
// in the container's log.
func (s *cmdSteps) Register(ctx context.Context) error {
	res, err := s.run(ctx, s.cfg.RegisterTimeout, "gc register", Spec{
		Path: s.cfg.GCBin,
		Args: []string{s.cfg.GCBin, "register", s.cfg.CityDir, "--name", s.cfg.CityName},
	})
	if err != nil {
		return err
	}
	if !res.TimedOut && res.ExitCode == 0 {
		return nil
	}
	msg := describeResult("gc register", res, s.cfg.RegisterTimeout)
	if cause := lastLineText(res.Output); cause != "" {
		msg += ": " + cause
	}
	return errors.New(msg)
}
