package go_ci_action

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const hostileEnvironmentStep = "Prepare hostile test environment"

// naiveModule holds one test for each way backstage lesson l2026-08-10-1058
// recurred. Each reads the machine instead of its own fixture, so each passes
// on a friendly machine.
var naiveModule = map[string]string{
	"go.mod": "module example.invalid/sample\n\ngo 1.21\n",
	// Shields the module when these tests themselves run below a stray go.work.
	"go.work": "go 1.21\n\nuse .\n",
	"cmd/sampletool/main.go": `package main

func main() { print("sampletool") }
`,
	"cmd/git/main.go": `package main

func main() {}
`,
	"naive_test.go": `package sample

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func run(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	command := exec.Command(name, args...)
	command.Dir = dir
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", name, err, output)
	}
	return strings.TrimSpace(string(output))
}

func TestReadsLocalTimeAsUTC(t *testing.T) {
	if hour := time.Date(2026, 9, 1, 19, 0, 0, 0, time.Local).UTC().Hour(); hour != 19 {
		t.Fatal(hour)
	}
}

func TestComparesALexicalTemporaryPath(t *testing.T) {
	lexical := t.TempDir()
	if physical, _ := filepath.EvalSymlinks(lexical); physical != lexical {
		t.Fatal(physical, lexical)
	}
}

func TestBuildsAModuleBelowTheTemporaryDirectory(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module m\n\ngo 1.21\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "m.go"), []byte("package m\n"), 0o600)
	run(t, dir, "go", "build", ".")
}

func TestCommitsWithoutAnIdentity(t *testing.T) {
	dir := t.TempDir()
	run(t, dir, "git", "init")
	run(t, dir, "git", "commit", "--allow-empty", "-m", "x")
}

func TestAssumesTheDefaultBranch(t *testing.T) {
	dir := t.TempDir()
	run(t, dir, "git", "init")
	if branch := run(t, dir, "git", "symbolic-ref", "--short", "HEAD"); branch != "main" {
		t.Fatal(branch)
	}
}

func TestReadsTheRewrittenRemote(t *testing.T) {
	dir := t.TempDir()
	run(t, dir, "git", "init")
	run(t, dir, "git", "remote", "add", "origin", "git@github.com:a/b.git")
	if url := run(t, dir, "git", "remote", "get-url", "origin"); url != "git@github.com:a/b.git" {
		t.Fatal(url)
	}
}

func TestRunsWhicheverBinaryIsOnThePath(t *testing.T) {
	if _, err := exec.LookPath("sampletool"); err == nil {
		run(t, ".", "sampletool")
	}
}
`,
}

// hostileRun is a friendly machine: UTC, no symlinks, GOWORK=off, an identity in
// the environment, and a runner configuration such as private-module setup writes.
type hostileRun struct {
	module, runnerTemp string
	environment        []string
}

func newHostileRun(t *testing.T) hostileRun {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := hostileRun{module: filepath.Join(root, "module"), runnerTemp: filepath.Join(root, "runner")}
	files := map[string]string{filepath.Join(root, "home/.gitconfig"): "[init]\n\tdefaultBranch = main\n[runner]\n\tcredential = kept\n"}
	for name, content := range naiveModule {
		files[filepath.Join(run.module, name)] = content
	}
	files[filepath.Join(root, "tmp/.keep")] = ""
	files[filepath.Join(run.runnerTemp, ".keep")] = ""
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	goEnvironment, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE", "GOPATH").Output()
	if err != nil {
		t.Fatal(err)
	}
	paths := strings.Split(strings.TrimSpace(string(goEnvironment)), "\n")
	run.environment = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Join(root, "home"), "TMPDIR=" + filepath.Join(root, "tmp"),
		"GOCACHE=" + paths[0], "GOMODCACHE=" + paths[1], "GOPATH=" + paths[2], "GOWORK=off", "GOTOOLCHAIN=local",
		"TZ=UTC", "RUNNER_TEMP=" + run.runnerTemp,
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.invalid", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.invalid",
	}
	return run
}

func (run hostileRun) script(script string, environment ...string) (string, error) {
	command := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script)
	command.Dir = run.module
	command.Env = append(slices.Clone(run.environment), environment...)
	output, err := command.CombinedOutput()
	return string(output), err
}

func (run hostileRun) prepare(t *testing.T) (hostileEnv string) {
	t.Helper()
	if output, err := run.script(namedWorkflowRunBlock(t, readGoCIWorkflow(t), hostileEnvironmentStep)); err != nil {
		t.Fatalf("prepare: %v\n%s", err, output)
	}
	return "HOSTILE_TEST_ENV=" + filepath.Join(run.runnerTemp, "h", "env.sh")
}

// testStepScript is a test step's script as a caller with no coverpkg gets it.
func testStepScript(t *testing.T, step string) string {
	t.Helper()
	return strings.NewReplacer(
		"${{ inputs.additional_go_test_path }}", "./...",
		"${{ inputs.coverpkg && format('-coverpkg={0}', inputs.coverpkg) || '' }}", "",
	).Replace(goCIWorkflowRunBlock(t, step))
}

func TestGoTestsThatReadTheMachineFailInTheHostileEnvironment(t *testing.T) {
	naive := regexp.MustCompile(`func (Test\w+)`).FindAllStringSubmatch(naiveModule["naive_test.go"], -1)
	for _, step := range []string{"Run tests without coverage", "Run additional go test", "Run tests with coverage"} {
		t.Run(step, func(t *testing.T) {
			run := newHostileRun(t)
			script := testStepScript(t, step)
			if own, other := `"$COVERAGE_COMMAND"`, step == "Run tests with coverage"; strings.Contains(script, own) != other || !strings.Contains(script, "go test ") {
				t.Fatalf("this is not the script of %q:\n%s", step, script)
			}

			if output, err := run.script(script, "HOSTILE_TEST_ENV=", "COVERAGE_COMMAND="); err != nil {
				t.Fatalf("the naive tests must pass on a friendly machine: %v\n%s", err, output)
			}
			output, err := run.script(script, run.prepare(t), "COVERAGE_COMMAND=")
			if err == nil {
				t.Fatalf("the hostile environment let every naive test pass:\n%s", output)
			}
			for _, name := range naive {
				if !strings.Contains(output, "--- FAIL: "+name[1]+" ") {
					t.Errorf("%s did not fail in the hostile environment:\n%s", name[1], output)
				}
			}
			if !strings.Contains(output, "auto-detection is disabled") {
				t.Errorf("git may still invent an identity from the account and host name:\n%s", output)
			}
		})
	}
}

func TestHostileEnvironmentReachesACustomCoverageCommand(t *testing.T) {
	run := newHostileRun(t)
	output, err := run.script(testStepScript(t, "Run tests with coverage"), run.prepare(t), "COVERAGE_COMMAND=echo zone=$TZ")
	if err != nil || !strings.Contains(output, "zone=Pacific/Kiritimati") {
		t.Fatalf("custom coverage command: %v\n%s", err, output)
	}
}

func TestHostileEnvironmentKeepsWhatTheTestsNeed(t *testing.T) {
	run := newHostileRun(t)
	for name, content := range map[string]string{
		filepath.Join(filepath.Dir(run.module), "home/.config/git/config"): "[runner]\n\txdg = kept too\n",
		filepath.Join(run.module, "installed/sampletool"):                  "#!/bin/sh\n",
	} {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	environment := run.prepare(t)
	// cmd/git shares its name with a real tool, which must not be shadowed.
	output, err := run.script(`. "$HOSTILE_TEST_ENV"; git config --global --includes runner.credential; git config --global --includes runner.xdg; command -v git; command -v sampletool; PATH="$PWD/installed:$PATH"; . "$HOSTILE_TEST_ENV"; command -v sampletool`, environment)
	if err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	lines := strings.Split(strings.TrimSpace(output), "\n")
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	decoys := filepath.Join(run.runnerTemp, "h", "bin")
	if want := []string{"kept", "kept too", realGit, filepath.Join(decoys, "sampletool"), filepath.Join(run.module, "installed/sampletool")}; !slices.Equal(lines, want) {
		t.Errorf("got %q, want %q", lines, want)
	}
}

func TestHostileEnvironmentIsOnUnlessTheCallerTurnsItOff(t *testing.T) {
	source, err := os.ReadFile(".github/workflows/workflow.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := string(source)
	if !regexp.MustCompile(`(?s)hostile_test_environment:\n\s+type: boolean\n\s+description: .{0,700}?required: false\n\s+default: true\n`).MatchString(workflow) {
		t.Error("hostile_test_environment must be a boolean input that defaults to true")
	}
	if !regexp.MustCompile(`- name: ` + hostileEnvironmentStep + `\n\s+if: .* && inputs\.hostile_test_environment }}\n`).MatchString(workflow) {
		t.Error("the preparation step must run only when the input is true")
	}
	const variable = `HOSTILE_TEST_ENV: ${{ inputs.hostile_test_environment && format('{0}/h/env.sh', runner.temp) || '' }}`
	if count := strings.Count(workflow, variable); count != 3 {
		t.Errorf("%d test steps receive the environment, want 3", count)
	}
}
