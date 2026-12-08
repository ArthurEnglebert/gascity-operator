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

func TestInstallMakesTheDirectoryFirst(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "opt", "city-agent")
	dir := filepath.Join(root, "gc", "cities", "example-city")
	var out, errOut bytes.Buffer
	if code := run([]string{"install", "--mkdir=" + dir, dest}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		t.Fatalf("the directory was not made: %v", err)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("the binary was not installed: %v", err)
	}
	// Already there: not an error, and nothing in it is touched.
	if err := os.WriteFile(filepath.Join(dir, "city.toml"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"install", "--mkdir", dir, dest}, &out, &errOut); code != 0 {
		t.Fatalf("second run: exit %d: %s", code, errOut.String())
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "city.toml")); string(b) != "x" {
		t.Fatal("the existing directory was touched")
	}
	// Without the option, the directory is not made; usage errors stay usage errors.
	if run([]string{"install"}, &out, &errOut) != 2 || run([]string{"install", "a", "b"}, &out, &errOut) != 2 {
		t.Fatal("bad usage must exit 2")
	}
}

func TestInstallMakesSeveralDirectories(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "opt", "city-agent")
	home := filepath.Join(root, "gc", "home", ".gc")
	city := filepath.Join(root, "gc", "cities", "example-city")
	var out, errOut bytes.Buffer
	if code := run([]string{"install", "--mkdir=" + home, "--mkdir", city, dest}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	for _, d := range []string{home, city} {
		if st, err := os.Stat(d); err != nil || !st.IsDir() {
			t.Fatalf("%s was not made: %v", d, err)
		}
	}
	// The cache directory is not made: it is the mount point of another volume.
	if _, err := os.Stat(filepath.Join(home, "cache")); !os.IsNotExist(err) {
		t.Fatalf("only the directories asked for are made: %v", err)
	}
	// A directory that cannot be made fails the step, and the binary is not installed.
	blocked := filepath.Join(root, "file")
	if err := os.WriteFile(blocked, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest2 := filepath.Join(root, "opt2", "city-agent")
	if code := run([]string{"install", "--mkdir=" + home, "--mkdir=" + filepath.Join(blocked, "sub"), dest2}, &out, &errOut); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if _, err := os.Stat(dest2); !os.IsNotExist(err) {
		t.Fatalf("the binary was installed after a failed mkdir: %v", err)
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
