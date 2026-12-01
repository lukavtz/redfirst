package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestSplitChanged(t *testing.T) {
	re := regexp.MustCompile(defaultTestPattern)
	cases := []struct {
		path  string
		tests bool
	}{
		{"main.go", false},
		{"internal/add.go", false},
		{"main_test.go", true},
		{"tests/add_test.py", true},
		{"test_parser.py", true},
		{"src/app.test.ts", true},
		{"src/app.spec.js", true},
		{"__tests__/button.tsx", true},
		{"spec/models/user_spec.rb", true},
		{"docs/testing.md", false},
		{"contest/entry.go", false},
	}
	for _, tc := range cases {
		source, tests := splitChanged([]string{tc.path}, re)
		if got := tests == 1; got != tc.tests {
			t.Errorf("%s: test classification = %v, want %v", tc.path, got, tc.tests)
		}
		if tc.tests != (len(source) == 0) {
			t.Errorf("%s: source classification = %v", tc.path, source)
		}
	}
}

func TestVacuousAndDetected(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go test in a fixture repository")
	}
	bin := buildBinary(t)
	repo := newFixture(t)

	// Branch work: fixes the bug and adds a test that catches it.
	write(t, repo, "calc.go", "package fixture\n\nfunc Add(a, b int) int { return a + b }\n")
	write(t, repo, "calc_test.go", `package fixture

import "testing"

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatalf("Add(2, 3) = %d", Add(2, 3))
	}
}
`)
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "fix add and cover it")

	// main advances after the branch: the revert must use the fork point, not
	// the newer base tip, or the "before" state is wrong.
	git(t, repo, "checkout", "-q", "main")
	write(t, repo, "calc.go", "package fixture\n\nfunc Add(a, b int) int { return a + b }\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "fix add on main too")
	git(t, repo, "checkout", "-q", "work")

	out, code := redfirst(t, bin, repo)
	if code != 0 {
		t.Fatalf("detected case: exit %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, "DETECTED") {
		t.Fatalf("detected case: missing DETECTED\n%s", out)
	}
	assertClean(t, repo)

	// Replace the real assertion with one that passes on both revisions.
	write(t, repo, "calc_test.go", `package fixture

import "testing"

func TestAdd(t *testing.T) {
	if 2+3 != 5 {
		t.Fatal("arithmetic is broken")
	}
}
`)
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "weaken the test")

	out, code = redfirst(t, bin, repo)
	if code != 1 {
		t.Fatalf("vacuous case: exit %d, want 1\n%s", code, out)
	}
	if !strings.Contains(out, "VACUOUS") {
		t.Fatalf("vacuous case: missing VACUOUS\n%s", out)
	}
	assertClean(t, repo)
}

func buildBinary(t *testing.T) string {
	t.Helper()
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "redfirst")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

func newFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "config", "user.name", "redfirst test")
	git(t, dir, "config", "user.email", "test@example.com")
	write(t, dir, "go.mod", "module fixture\n\ngo 1.27\n")
	write(t, dir, "calc.go", "package fixture\n\nfunc Add(a, b int) int { return a - b }\n")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-qm", "buggy add")
	git(t, dir, "checkout", "-qb", "work")
	return dir
}

func redfirst(t *testing.T, bin, repo string) (string, int) {
	t.Helper()
	cmd := exec.Command(bin, "--base", "main", "--", "go", "test", "./...")
	cmd.Dir = repo
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("run: %v\n%s", err, out)
	}
	return string(out), exit.ExitCode()
}

func assertClean(t *testing.T, repo string) {
	t.Helper()
	out := git(t, repo, "status", "--porcelain")
	if strings.TrimSpace(out) != "" {
		t.Fatalf("worktree not restored:\n%s", out)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
