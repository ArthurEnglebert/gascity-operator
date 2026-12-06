package cityagent

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// GitCredential implements the git credential helper protocol for the one
// Secret the kubelet mounts for the seed: a kubernetes.io/basic-auth Secret
// has the files "username" and "password" in dir.
//
// git calls `<helper> get` and reads key=value lines from stdout. For `get`
// the helper prints exactly username= and password=; for any other operation
// (store, erase) and when a file is missing it prints nothing. Nothing else is
// ever written to out: git would take it for protocol.
func GitCredential(dir, op string, out io.Writer) {
	if op != "get" {
		return
	}
	user, errU := readTrimmed(filepath.Join(dir, "username"))
	pass, errP := readTrimmed(filepath.Join(dir, "password"))
	if errU != nil || errP != nil {
		return
	}
	fmt.Fprintf(out, "username=%s\npassword=%s\n", user, pass)
}

func readTrimmed(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}
