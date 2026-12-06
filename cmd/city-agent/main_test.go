package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestInstallCopiesTheBinaryAtomically(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "opt", "gascity", "city-agent")
	if err := copyExecutable(src, dest); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dest)
	if err != nil || string(b) != "binary" {
		t.Fatalf("copy = %q, %v", b, err)
	}
	st, _ := os.Stat(dest)
	if st.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v", st.Mode())
	}
	entries, _ := os.ReadDir(filepath.Dir(dest))
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}

func TestGitCredentialSubcommand(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "username"), []byte("u"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "password"), []byte("p"), 0o600)
	var out, errOut bytes.Buffer
	if code := run([]string{"git-credential", "--dir", dir, "get"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if out.String() != "username=u\npassword=p\n" {
		t.Fatalf("stdout = %q", out.String())
	}
}

func TestUsageErrors(t *testing.T) {
	var out, errOut bytes.Buffer
	if run(nil, &out, &errOut) != 2 || run([]string{"nope"}, &out, &errOut) != 2 {
		t.Fatal("bad usage must exit 2")
	}
	if run([]string{"run"}, &out, &errOut) != 2 {
		t.Fatal("run without required flags must exit 2")
	}
}
