// redfirst proves that the tests in a change can actually fail.
//
// It reverts every changed source file to the base ref while keeping the
// change's test files, then runs the project's own test command. If the tests
// still pass, they do not detect the change: the suite is vacuous for this
// diff.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var version = "0.1.3"

// Common test-file conventions across languages. Users override with --tests.
const defaultTestPattern = `(^|/)(tests?|__tests__|specs?)/|(^|/)test_[^/]*\.py$|_test\.(go|py)$|\.(test|spec)\.[^/]+$`

const outputTailBytes = 8192

type options struct {
	base       string
	testGlob   string
	allowDirty bool
	jsonOut    bool
	command    []string
}

type result struct {
	Version    string `json:"version"`
	Base       string `json:"base"`
	BaseCommit string `json:"baseCommit"`
	Head       string `json:"head"`
	Changed    int    `json:"changed"`
	Tests      int    `json:"tests"`
	Source     int    `json:"source"`
	Verdict    string `json:"verdict"`
	ExitCode   int    `json:"exitCode"`
	DurationMS int64  `json:"durationMs"`
	OutputTail string `json:"outputTail,omitempty"`
	Error      string `json:"error,omitempty"`
}

func main() {
	os.Exit(runMain(os.Args[1:]))
}

func runMain(args []string) (code int) {
	opts, err := parseArgs(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stdout, usage())
			return 0
		}
		fmt.Fprintln(os.Stderr, "redfirst:", err)
		fmt.Fprintln(os.Stderr, usage())
		return 2
	}

	repo, err := gitText("", "rev-parse", "--show-toplevel")
	if err != nil {
		return fail(opts, "not a git repository", err)
	}
	repo = strings.TrimSpace(repo)

	dirty, err := gitText(repo, "status", "--porcelain")
	if err != nil {
		return fail(opts, "cannot read git status", err)
	}
	if strings.TrimSpace(dirty) != "" && !opts.allowDirty {
		return fail(opts, "worktree is dirty", errors.New("commit or stash changes, or pass --allow-dirty"))
	}

	base := opts.base
	if base == "" {
		base, err = resolveBase(repo)
		if err != nil {
			return fail(opts, "cannot resolve a base ref", err)
		}
	}
	if _, err := gitText(repo, "rev-parse", "--verify", base+"^{commit}"); err != nil {
		return fail(opts, "base ref does not exist: "+base, err)
	}
	mergeBase, err := gitText(repo, "merge-base", base, "HEAD")
	if err != nil {
		return fail(opts, "cannot find a merge base with "+base, err)
	}
	mergeBase = strings.TrimSpace(mergeBase)
	mergeBaseShort, err := gitText(repo, "rev-parse", "--short", mergeBase)
	if err != nil {
		return fail(opts, "cannot shorten the merge base", err)
	}
	mergeBaseShort = strings.TrimSpace(mergeBaseShort)
	head, err := gitText(repo, "rev-parse", "--short", "HEAD")
	if err != nil {
		return fail(opts, "cannot resolve HEAD", err)
	}
	head = strings.TrimSpace(head)

	changed, err := changedPaths(repo, mergeBase)
	if err != nil {
		return fail(opts, "cannot diff against "+base, err)
	}
	if len(changed) == 0 {
		return emit(opts, result{Base: base, Head: head, Verdict: "skipped"}, "skipped: no changes against "+base)
	}

	testRE, err := regexp.Compile(defaultTestPattern)
	if err != nil {
		return fail(opts, "internal: bad default test pattern", err)
	}
	if opts.testGlob != "" {
		testRE, err = regexp.Compile(opts.testGlob)
		if err != nil {
			return fail(opts, "invalid --tests regexp", err)
		}
	}

	source, tests := splitChanged(changed, testRE)

	baseResult := result{
		Base:       base,
		BaseCommit: mergeBaseShort,
		Head:       head,
		Changed:    len(changed),
		Tests:      tests,
		Source:     len(source),
	}
	if len(source) == 0 {
		baseResult.Verdict = "skipped"
		return emit(opts, baseResult, "skipped: only test files changed; nothing to falsify")
	}

	states, err := snapshot(repo, source)
	if err != nil {
		return fail(opts, "cannot snapshot source files", err)
	}
	if err := applyBase(repo, mergeBase, source); err != nil {
		_ = restore(repo, states)
		return fail(opts, "cannot revert source files to "+base, err)
	}
	restored := false
	restoreNow := func() error {
		if restored {
			return nil
		}
		restored = true
		return restore(repo, states)
	}
	defer func() {
		if err := restoreNow(); err != nil {
			fmt.Fprintln(os.Stderr, "redfirst: FAILED TO RESTORE WORKTREE:", err)
			fmt.Fprintln(os.Stderr, "redfirst: run `git checkout -- .` before continuing")
			code = 2
		}
	}()

	say(opts, "redfirst %s", version)
	say(opts, "base: %s (%s)", base, mergeBaseShort)
	say(opts, "head: %s", head)
	say(opts, "changed: %d files (%d tests, %d source)", len(changed), tests, len(source))
	say(opts, "reverting %d source files to %s", len(source), mergeBaseShort)
	say(opts, "run: %s", strings.Join(opts.command, " "))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	exit, tail, elapsed, err := runCommand(ctx, repo, opts.command, opts.jsonOut)
	if err != nil {
		return fail(opts, "cannot run the test command", err)
	}
	if ctx.Err() != nil {
		if err := restoreNow(); err != nil {
			fmt.Fprintln(os.Stderr, "redfirst: FAILED TO RESTORE WORKTREE:", err)
			return 2
		}
		say(opts, "interrupted; worktree restored")
		return 130
	}
	if err := restoreNow(); err != nil {
		return fail(opts, "cannot restore source files", err)
	}

	baseResult.ExitCode = exit
	baseResult.DurationMS = elapsed.Milliseconds()
	baseResult.OutputTail = string(tail)

	if exit == 0 {
		baseResult.Verdict = "vacuous"
		emit(opts, baseResult, "VACUOUS: tests pass with sources reverted to "+base+" ("+mergeBaseShort+")\n"+
			"the change is not detected; the tests prove nothing about this diff")
		return 1
	}

	baseResult.Verdict = "detected"
	emit(opts, baseResult, fmt.Sprintf("DETECTED: tests fail without the source change (exit %d)", exit))
	return 0
}

func usage() string {
	return `usage: redfirst [flags] -- <test command>

  redfirst --base origin/main -- go test ./...
  redfirst --base origin/main --tests '(_test\.go|tests/)' -- pytest -q

flags:
  --base <ref>     git ref to compare against (default: origin/main, main, origin/master, master)
  --tests <regexp> test-file path pattern (default: common conventions)
  --allow-dirty    run even when the worktree has uncommitted changes
  --json           machine-readable result on stdout

exit codes: 0 detected, 1 vacuous, 2 error, 130 interrupted`
}

func parseArgs(args []string) (options, error) {
	var opts options
	fs := flag.NewFlagSet("redfirst", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.base, "base", "", "")
	fs.StringVar(&opts.testGlob, "tests", "", "")
	fs.BoolVar(&opts.allowDirty, "allow-dirty", false, "")
	fs.BoolVar(&opts.jsonOut, "json", false, "")
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	opts.command = fs.Args()
	if len(opts.command) == 0 {
		return opts, errors.New("missing test command")
	}
	return opts, nil
}

func splitChanged(changed []string, testRE *regexp.Regexp) (source []string, tests int) {
	for _, path := range changed {
		if testRE.MatchString(path) {
			tests++
			continue
		}
		source = append(source, path)
	}
	return source, tests
}

func resolveBase(repo string) (string, error) {
	for _, candidate := range []string{"origin/main", "main", "origin/master", "master"} {
		if _, err := gitText(repo, "rev-parse", "--verify", candidate+"^{commit}"); err == nil {
			return candidate, nil
		}
	}
	return "", errors.New("pass --base <ref>")
}

func changedPaths(repo, base string) ([]string, error) {
	out, err := gitOutput(repo, "diff", "--name-only", "-z", base+"...HEAD")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, path := range strings.Split(string(out), "\x00") {
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

type fileState struct {
	rel    string
	data   []byte
	exists bool
	mode   os.FileMode
}

func snapshot(repo string, paths []string) ([]fileState, error) {
	states := make([]fileState, 0, len(paths))
	for _, rel := range paths {
		state, err := readState(repo, rel)
		if err != nil {
			return nil, err
		}
		states = append(states, state)
	}
	return states, nil
}

func readState(repo, rel string) (fileState, error) {
	if err := safeRel(rel); err != nil {
		return fileState{}, err
	}
	full := filepath.Join(repo, filepath.FromSlash(rel))
	info, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return fileState{rel: rel}, nil
	}
	if err != nil {
		return fileState{}, err
	}
	if !info.Mode().IsRegular() {
		return fileState{}, fmt.Errorf("%s: not a regular file", rel)
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return fileState{}, err
	}
	return fileState{rel: rel, data: data, exists: true, mode: info.Mode().Perm()}, nil
}

func applyBase(repo, base string, paths []string) error {
	for _, rel := range paths {
		if err := safeRel(rel); err != nil {
			return err
		}
		data, exists, err := showFile(repo, base, rel)
		if err != nil {
			return err
		}
		full := filepath.Join(repo, filepath.FromSlash(rel))
		if !exists {
			if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if err := writeFile(full, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func restore(repo string, states []fileState) error {
	var errs []error
	for i := len(states) - 1; i >= 0; i-- {
		state := states[i]
		full := filepath.Join(repo, filepath.FromSlash(state.rel))
		if !state.exists {
			if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		mode := state.mode
		if mode == 0 {
			mode = 0o644
		}
		if err := writeFile(full, state.data, mode); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func showFile(repo, rev, rel string) ([]byte, bool, error) {
	out, err := gitOutput(repo, "show", rev+":"+rel)
	if err != nil {
		// A path absent from the base ref is expected for files added by the change.
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return out, true, nil
}

func writeFile(full string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, data, mode)
}

func safeRel(rel string) error {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("refusing path outside the repository: %s", rel)
	}
	return nil
}

func gitText(dir string, args ...string) (string, error) {
	out, err := gitOutput(dir, args...)
	return string(out), err
}

func gitOutput(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = err.Error()
		}
		return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), message)
	}
	return out, nil
}

type tailBuffer struct {
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func runCommand(ctx context.Context, dir string, argv []string, quiet bool) (int, []byte, time.Duration, error) {
	start := time.Now()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Stdin = os.Stdin

	tail := &tailBuffer{max: outputTailBytes}
	stdout, stderr := io.Writer(os.Stdout), io.Writer(os.Stderr)
	if quiet {
		stdout, stderr = os.Stderr, os.Stderr
	}
	cmd.Stdout = io.MultiWriter(stdout, tail)
	cmd.Stderr = io.MultiWriter(stderr, tail)

	err := cmd.Run()
	if err == nil {
		return 0, tail.buf, time.Since(start), nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), tail.buf, time.Since(start), nil
	}
	return 0, tail.buf, time.Since(start), err
}

func say(opts options, format string, args ...any) {
	if opts.jsonOut {
		fmt.Fprintf(os.Stderr, format+"\n", args...)
		return
	}
	fmt.Fprintf(os.Stdout, format+"\n", args...)
}

func emit(opts options, res result, message string) int {
	res.Version = version
	say(opts, "%s", message)
	if opts.jsonOut {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(res); err != nil {
			fmt.Fprintln(os.Stderr, "redfirst: cannot encode json:", err)
			return 2
		}
	}
	switch res.Verdict {
	case "vacuous":
		return 1
	case "detected", "skipped":
		return 0
	default:
		return 2
	}
}

func fail(opts options, message string, err error) int {
	res := result{Version: version, Verdict: "error", Error: message + ": " + err.Error()}
	fmt.Fprintln(os.Stderr, "redfirst:", message+":", err)
	if opts.jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(res)
	}
	return 2
}
