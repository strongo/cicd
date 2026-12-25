package go_ci_action

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const noPublicationStep = "Require a deliberate decision not to publish"

// releaseHistory is a scratch repository whose commits change real files.
type releaseHistory struct {
	t   *testing.T
	dir string
}

func newReleaseHistory(t *testing.T) releaseHistory {
	t.Helper()
	history := releaseHistory{t: t, dir: t.TempDir()}
	history.git("init", "--initial-branch=main", "-q")
	history.git("config", "user.email", "release-test@example.invalid")
	history.git("config", "user.name", "Release Test")
	history.commit("chore: bootstrap", "README.md")
	return history
}

func (history releaseHistory) git(args ...string) {
	history.t.Helper()
	command := exec.Command("git", args...)
	command.Dir = history.dir
	if output, err := command.CombinedOutput(); err != nil {
		history.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
}

func (history releaseHistory) commit(subject string, files ...string) {
	history.t.Helper()
	for _, file := range files {
		path := filepath.Join(history.dir, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			history.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(subject), 0o600); err != nil {
			history.t.Fatal(err)
		}
	}
	history.git("add", "-A")
	history.git("commit", "-q", "--allow-empty", "-m", subject)
}

// decide runs the real step with a gh that answers the release lookup with
// ghScript, and returns the decision and the step's output.
func (history releaseHistory) decide(latestTag, ghScript string) (decision, output string, err error) {
	history.t.Helper()
	bin := history.t.TempDir()
	if writeErr := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/bash\n"+ghScript+"\n"), 0o700); writeErr != nil {
		history.t.Fatal(writeErr)
	}
	outputFile := filepath.Join(history.t.TempDir(), "github-output")
	if writeErr := os.WriteFile(outputFile, nil, 0o600); writeErr != nil {
		history.t.Fatal(writeErr)
	}
	raw, err := runBash(history.dir, releaseWorkflowRunBlock(history.t, noPublicationStep), map[string]string{
		"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"), "GITHUB_OUTPUT": outputFile,
		"LATEST_TAG": latestTag, "REPO": "acme/cli", "GH_TOKEN": "test",
	})
	written, readErr := os.ReadFile(outputFile)
	if readErr != nil {
		history.t.Fatal(readErr)
	}
	return strings.TrimSpace(string(written)), string(raw), err
}

const (
	noReleaseLookup = `echo "unexpected gh $*" >&2; exit 30`
	notReleasable   = "release_decision=not_releasable"
)

func TestReleaseWithoutAVersionPassesOnlyWhenItWasDecided(t *testing.T) {
	type commit struct {
		subject string
		files   []string
	}
	for _, tc := range []struct {
		name     string
		commits  []commit
		wantFail string // a fragment of the error; "" means a deliberate no-op
	}{
		{"non-releasing titles", []commit{{"docs(cli): explain", []string{"main.go"}}, {"refactor: move", []string{"a/b.go"}}}, ""},
		{"unreadable title without Go changes", []commit{{"Update the readme", []string{"README.md"}}}, ""},
		{"unreadable title on tests only", []commit{{"More tests", []string{"a/b_test.go", "a/testdata/c.go"}}}, ""},
		{"no commit at all", nil, ""},
		// sneat-dev/wb after v0.65.0.
		{"generic squash title", []commit{{"Merge 1 worktree candidates into main", []string{"cmd/wb/main.go"}}}, `"Merge 1 worktree candidates into main" changes cmd/wb/main.go`},
		{"dependency update", []commit{{"Bump the toolchain", []string{"go.mod"}}}, "changes go.mod"},
		{"nested module", []commit{{"Bump the toolchain", []string{"tools/go.sum"}}}, "changes tools/go.sum"},
		{"hidden behind a later deliberate commit", []commit{{"Add export (#142)", []string{"export.go"}}, {"docs: export", []string{"README.md"}}}, "changes export.go"},
		{"revert without a type", []commit{{`Revert "feat: export"`, []string{"export.go"}}}, "changes export.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := newReleaseHistory(t)
			history.git("tag", "v1.2.3")
			history.commit("ci: after the release", "ci.yml")
			for _, commit := range tc.commits {
				history.commit(commit.subject, commit.files...)
			}
			decision, output, err := history.decide("v1.2.3", noReleaseLookup)
			if tc.wantFail == "" {
				if err != nil || decision != notReleasable {
					t.Fatalf("decision = %q, %v\n%s", decision, err, output)
				}
				return
			}
			if err == nil || decision != "" || !strings.Contains(output, "::error title=Go changes would not be released::") || !strings.Contains(output, tc.wantFail) {
				t.Fatalf("decision = %q, %v\n%s", decision, err, output)
			}
		})
	}
}

func TestReleaseWithoutAVersionReadsMergedCommitsAndTheFirstRelease(t *testing.T) {
	history := newReleaseHistory(t)
	history.git("tag", "v1.2.3")
	history.git("switch", "-q", "-c", "topic")
	history.commit("Speed it up", "fast.go")
	history.git("switch", "-q", "main")
	history.git("merge", "-q", "--no-ff", "-m", "Merge pull request #7 from acme/topic", "topic")
	if _, output, err := history.decide("v1.2.3", noReleaseLookup); err == nil || !strings.Contains(output, `"Speed it up" changes fast.go`) || strings.Contains(output, "Merge pull request") {
		t.Fatalf("a commit behind a merge: %v\n%s", err, output)
	}
	if _, output, err := history.decide("", noReleaseLookup); err == nil || !strings.Contains(output, "since the first commit") {
		t.Fatalf("a repository without a tag: %v\n%s", err, output)
	}
}

// sneat-cli (2026-08-31): the CI job tagged the merge commit first, so the
// release run found nothing to do and went green on every merge.
func TestReleaseWithoutAVersionFailsOnATagNobodyReleased(t *testing.T) {
	for _, tc := range []struct{ name, tag, gh, want string }{
		{"released", "v1.2.4", `echo https://example.invalid/release`, ""},
		{"prefixed tag", "cli/v1.2.4", `[ "$2" = repos/acme/cli/releases/tags/cli%2Fv1.2.4 ] || exit 30; echo ok`, ""},
		{"never released", "v1.2.4", `echo 'gh: Not Found (HTTP 404)' >&2; exit 1`, "::error title=Tagged but never released::v1.2.4"},
		{"unknown", "v1.2.4", `echo 'gh: Bad Gateway (HTTP 502)' >&2; exit 1`, "::error title=Release state unknown::"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := newReleaseHistory(t)
			history.commit("feat: export", "export.go")
			history.git("tag", tc.tag)
			decision, output, err := history.decide(tc.tag, tc.gh)
			if tc.want == "" {
				if err != nil || decision != notReleasable {
					t.Fatalf("decision = %q, %v\n%s", decision, err, output)
				}
				return
			}
			if err == nil || decision != "" || !strings.Contains(output, tc.want) {
				t.Fatalf("decision = %q, %v\n%s", decision, err, output)
			}
		})
	}
}

// The step must run exactly when no version was computed, and must agree with
// git-cliff on which titles are deliberate.
func TestReleaseWithoutAVersionIsWiredIntoTheReleaseJob(t *testing.T) {
	workflow := readReleaseWorkflow(t)
	start := strings.Index(workflow, "      - name: "+noPublicationStep+"\n")
	resolve := strings.Index(workflow, "      - name: Resolve configured default bump\n")
	tag := strings.Index(workflow, "      - name: Determine and push guarded tag\n")
	if resolve < 0 || start < resolve || tag < start {
		t.Fatalf("step order: resolve %d, decision %d, tag %d", resolve, start, tag)
	}
	step := workflow[start:tag]
	for _, want := range []string{
		"github.ref == 'refs/heads/main'",
		"steps.resolved_bump.outputs.new_version == ''",
		"steps.retry_native_tag.outputs.tag == ''",
		"steps.retry_native_tag.outputs.already_published != 'true'",
		`deliberate='^(chore|ci|docs|refactor)(\(.+\))?:'`,
	} {
		if !strings.Contains(step, want) {
			t.Errorf("step does not contain %q", want)
		}
	}
	for _, want := range []string{
		`message = "^(chore|ci|docs|refactor)(\\(.+\\))?:", skip = true`,
		"release_decision: ${{ steps.no_publication.outputs.release_decision }}",
		"value: ${{ jobs.release.outputs.release_decision }}",
	} {
		if !strings.Contains(workflow, want) {
			t.Errorf("workflow does not contain %q", want)
		}
	}
}
