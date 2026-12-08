// Command city-agent is the entry point of a city Pod.
//
//	city-agent run [flags]               seed, run and watch gc, serve the probes
//	city-agent install [--mkdir D]... <dest>
//	                                     copy this binary to <dest> (init container),
//	                                     after making each directory D that is given
//	city-agent git-credential [--dir D] <op>
//	                                     git credential helper for the seed's Secret
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/gastownhall/gascity-operator/internal/cityagent"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: city-agent run|install|git-credential")
		return 2
	}
	switch args[0] {
	case "run":
		return runAgent(args[1:], stderr)
	case "install":
		return install(args[1:], stderr)
	case "git-credential":
		return gitCredential(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "city-agent: unknown command %q\n", args[0])
		return 2
	}
}

func runAgent(args []string, stderr io.Writer) int {
	cfg := cityagent.DefaultConfig()
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfg.Bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(stderr, "city-agent: %v\n", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := cityagent.NewAgent(cfg).Run(ctx); err != nil {
		fmt.Fprintf(stderr, "city-agent: %v\n", err)
		return 1
	}
	return 0
}

// install copies the running binary to dest, so that a city image that has no
// agent can run it. The copy is atomic: the container never sees half a file.
func install(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var mkdirs []string
	fs.Func("mkdir", "a directory to make first (with its parents), as the user the init container runs as; may be repeated", func(d string) error {
		if d != "" {
			mkdirs = append(mkdirs, d)
		}
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: city-agent install [--mkdir <dir>]... <dest>")
		return 2
	}
	dest := fs.Arg(0)
	for _, d := range mkdirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			fmt.Fprintf(stderr, "city-agent: %v\n", err)
			return 1
		}
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "city-agent: %v\n", err)
		return 1
	}
	if err := copyExecutable(self, dest); err != nil {
		fmt.Fprintf(stderr, "city-agent: %v\n", err)
		return 1
	}
	return 0
}

func copyExecutable(src, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".city-agent-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dest)
}

func gitCredential(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("git-credential", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", "/secrets/git", "directory of the mounted basic-auth Secret")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	op := ""
	if fs.NArg() > 0 {
		op = fs.Arg(0)
	}
	cityagent.GitCredential(*dir, op, stdout)
	return 0
}
