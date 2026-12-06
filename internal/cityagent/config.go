// Package cityagent is the entry point of a city Pod. It seeds the city
// directory once, runs and watches `gc supervisor run`, registers the city and
// serves /healthz, /readyz and /state for the kubelet and the operator.
package cityagent

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Source kinds.
const (
	SourceGit      = "git"
	SourceExisting = "existing"
)

var cityNameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// Config is the configuration of `city-agent run`.
type Config struct {
	CityName string
	CityDir  string

	Source          string
	GitURL          string
	GitRef          string
	GitPath         string
	GitCredentials  string // directory where the kubelet mounted the basic-auth Secret; empty when none
	SeedTmpDir      string // where a git source is cloned before gc init --from
	StateDir        string // holds the "seeded" marker, outside gc's own directory
	IdentityName    string
	IdentityEmail   string
	DoltHost        string
	DoltPort        int
	DoltDatabase    string
	Listen          string
	SupervisorAddr  string
	GCBin           string
	GitBin          string
	DoltBin         string
	BdBin           string
	StopTimeout     time.Duration
	CloneTimeout    time.Duration
	InitTimeout     time.Duration
	RegisterTimeout time.Duration
	RetryInterval   time.Duration
	BackoffMin      time.Duration
	BackoffMax      time.Duration
	HealthStall     time.Duration
	PollInterval    time.Duration
	Subreaper       bool
}

// DefaultConfig returns the defaults of every option.
func DefaultConfig() Config {
	return Config{
		Source:          SourceGit,
		GitRef:          "main",
		SeedTmpDir:      "/gc/seed-tmp",
		StateDir:        "/gc/state/city-agent",
		IdentityName:    "Gas City",
		IdentityEmail:   "gascity@localhost",
		DoltPort:        3307,
		Listen:          ":8080",
		SupervisorAddr:  "127.0.0.1:8372",
		GCBin:           "gc",
		GitBin:          "git",
		DoltBin:         "dolt",
		BdBin:           "bd",
		StopTimeout:     50 * time.Second,
		CloneTimeout:    5 * time.Minute,
		InitTimeout:     10 * time.Minute,
		RegisterTimeout: 5 * time.Minute,
		RetryInterval:   time.Minute,
		BackoffMin:      time.Second,
		BackoffMax:      30 * time.Second,
		HealthStall:     60 * time.Second,
		PollInterval:    2 * time.Second,
	}
}

// Bind registers every option on fs, with the values of c as defaults.
func (c *Config) Bind(fs *flag.FlagSet) {
	fs.StringVar(&c.CityName, "city-name", c.CityName, "name under which the supervisor knows the city")
	fs.StringVar(&c.CityDir, "city-dir", c.CityDir, "the city directory; its base name is the city name")
	fs.StringVar(&c.Source, "source", c.Source, "where the city comes from: git or existing")
	fs.StringVar(&c.GitURL, "git-url", c.GitURL, "https URL of the repository (source=git)")
	fs.StringVar(&c.GitRef, "git-ref", c.GitRef, "branch or tag to clone (source=git)")
	fs.StringVar(&c.GitPath, "git-path", c.GitPath, "directory of the repository that holds the city (source=git)")
	fs.StringVar(&c.GitCredentials, "git-credentials-dir", c.GitCredentials, "directory of the mounted basic-auth Secret")
	fs.StringVar(&c.SeedTmpDir, "seed-tmp-dir", c.SeedTmpDir, "scratch directory for the clone")
	fs.StringVar(&c.StateDir, "state-dir", c.StateDir, "directory of the agent's own state (the seeded marker)")
	fs.StringVar(&c.IdentityName, "identity-name", c.IdentityName, "git and Dolt user name")
	fs.StringVar(&c.IdentityEmail, "identity-email", c.IdentityEmail, "git and Dolt user email")
	fs.StringVar(&c.DoltHost, "dolt-host", c.DoltHost, "host of the Dolt server")
	fs.IntVar(&c.DoltPort, "dolt-port", c.DoltPort, "port of the Dolt server")
	fs.StringVar(&c.DoltDatabase, "dolt-database", c.DoltDatabase, "database of the city")
	fs.StringVar(&c.Listen, "listen", c.Listen, "address of the probe server")
	fs.StringVar(&c.SupervisorAddr, "supervisor-addr", c.SupervisorAddr, "address of the gc supervisor API")
	fs.StringVar(&c.GCBin, "gc-bin", c.GCBin, "the gc binary")
	fs.StringVar(&c.GitBin, "git-bin", c.GitBin, "the git binary")
	fs.StringVar(&c.DoltBin, "dolt-bin", c.DoltBin, "the dolt binary")
	fs.StringVar(&c.BdBin, "bd-bin", c.BdBin, "the bd binary")
	fs.DurationVar(&c.StopTimeout, "stop-timeout", c.StopTimeout, "how long gc gets after SIGTERM before SIGKILL")
	fs.DurationVar(&c.CloneTimeout, "clone-timeout", c.CloneTimeout, "limit of git clone")
	fs.DurationVar(&c.InitTimeout, "init-timeout", c.InitTimeout, "limit of gc init")
	fs.DurationVar(&c.RegisterTimeout, "register-timeout", c.RegisterTimeout, "limit of gc register")
	fs.DurationVar(&c.RetryInterval, "retry-interval", c.RetryInterval, "pause between two attempts of a failed step")
	fs.DurationVar(&c.BackoffMin, "backoff-min", c.BackoffMin, "first pause before restarting gc")
	fs.DurationVar(&c.BackoffMax, "backoff-max", c.BackoffMax, "longest pause before restarting gc")
	fs.DurationVar(&c.HealthStall, "health-stall", c.HealthStall, "how long a live gc may fail to answer before /healthz says 503")
	fs.DurationVar(&c.PollInterval, "poll-interval", c.PollInterval, "how often the agent asks gc how it is")
	fs.BoolVar(&c.Subreaper, "subreaper", c.Subreaper, "adopt orphaned processes even when not PID 1")
}

// Validate checks the configuration and returns every problem found.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if !cityNameRE.MatchString(c.CityName) || len(c.CityName) > 52 {
		add("--city-name %q is not a valid city name", c.CityName)
	}
	if c.CityDir == "" {
		add("--city-dir is required")
	} else if base := baseName(c.CityDir); base != c.CityName {
		add("the base name of --city-dir (%q) must be the city name (%q)", base, c.CityName)
	}
	switch c.Source {
	case SourceGit:
		u, err := url.Parse(c.GitURL)
		switch {
		case err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "":
			add("--git-url must be an http or https URL")
		case u.User != nil:
			add("--git-url must not carry credentials")
		}
		if c.GitRef == "" {
			add("--git-ref is required")
		}
		if strings.HasPrefix(c.GitPath, "/") || strings.Contains(c.GitPath, "..") {
			add("--git-path must be a relative path inside the repository")
		}
	case SourceExisting:
	default:
		add("--source must be %q or %q", SourceGit, SourceExisting)
	}
	if c.DoltHost == "" || c.DoltPort <= 0 || c.DoltPort > 65535 {
		add("--dolt-host and --dolt-port are required")
	}
	if c.DoltDatabase == "" {
		add("--dolt-database is required")
	}
	if c.StateDir == "" {
		add("--state-dir is required")
	}
	if c.BackoffMin <= 0 || c.BackoffMax < c.BackoffMin {
		add("--backoff-min must be positive and not above --backoff-max")
	}
	if c.PollInterval <= 0 || c.RetryInterval <= 0 || c.StopTimeout <= 0 {
		add("--poll-interval, --retry-interval and --stop-timeout must be positive")
	}
	return errors.Join(errs...)
}

func baseName(p string) string {
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}
