package go_ci_action

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func (history releaseHistory) gitAt(when time.Time, args ...string) {
	history.t.Helper()
	command := exec.Command("git", args...)
	command.Dir = history.dir
	command.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+when.Format(time.RFC3339))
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
	return history.decideWith(latestTag, ghScript, nil)
}

func (history releaseHistory) decideWith(latestTag, ghScript string, extra map[string]string) (decision, output string, err error) {
	history.t.Helper()
	bin := history.t.TempDir()
	for name, script := range map[string]string{"gh": ghScript, "sleep": `echo "slept $1"`} {
		if writeErr := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+script+"\n"), 0o700); writeErr != nil {
			history.t.Fatal(writeErr)
		}
	}
	outputFile := filepath.Join(history.t.TempDir(), "github-output")
	if writeErr := os.WriteFile(outputFile, nil, 0o600); writeErr != nil {
		history.t.Fatal(writeErr)
	}
	env := map[string]string{
		"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"), "GITHUB_OUTPUT": outputFile,
		"LATEST_TAG": latestTag, "REPO": "acme/cli", "GH_TOKEN": "test", "PUBLIC_RELEASES": "true",
		"REAL_PATH": os.Getenv("PATH"),
	}
	for name, value := range extra {
		if name == "git" {
			if writeErr := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/bash\n"+value+"\n"), 0o700); writeErr != nil {
				history.t.Fatal(writeErr)
			}
			continue
		}
		env[name] = value
	}
	raw, err := runBash(history.dir, releaseWorkflowRunBlock(history.t, noPublicationStep), env)
	written, readErr := os.ReadFile(outputFile)
	if readErr != nil {
		history.t.Fatal(readErr)
	}
	return strings.TrimSpace(string(written)), string(raw), err
}

const (
	released      = `echo https://example.invalid/release`
	notFound      = `echo 'gh: Not Found (HTTP 404)' >&2; exit 1`
	notReleasable = "release_decision=not_releasable"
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
		{"non-ASCII path", []commit{{"Add naive", []string{"naïve.go"}}}, "changes naïve.go"},
		{"quoted path", []commit{{"Add odd", []string{`a"b/x.go`}}}, `changes a"b/x.go`},
		{"revert without a type", []commit{{`Revert "feat: export"`, []string{"export.go"}}}, "changes export.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := newReleaseHistory(t)
			history.git("tag", "v1.2.3")
			history.commit("ci: after the release", "ci.yml")
			for _, commit := range tc.commits {
				history.commit(commit.subject, commit.files...)
			}
			decision, output, err := history.decide("v1.2.3", released)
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
	if _, output, err := history.decide("v1.2.3", released); err == nil || !strings.Contains(output, `"Speed it up" changes fast.go`) || strings.Contains(output, "Merge pull request") {
		t.Fatalf("a commit behind a merge: %v\n%s", err, output)
	}
	if _, output, err := history.decide("", released); err == nil || !strings.Contains(output, "since the first commit") {
		t.Fatalf("a repository without a tag: %v\n%s", err, output)
	}
}

// sneat-cli (2026-08-31): the CI job tagged the merge commit first, so the
// release run found nothing to do and went green on every merge.
func TestReleaseWithoutAVersionFailsOnATagNobodyReleased(t *testing.T) {
	for _, tc := range []struct{ name, tag, gh, want string }{
		{"released", "v1.2.4", released, ""},
		{"released while the run waits", "v1.2.4", `[ -e "$0.again" ] || { touch "$0.again"; echo 'gh: Not Found (HTTP 404)' >&2; exit 1; }`, ""},
		{"prefixed tag", "cli/v1.2.4", `[ "$2" = repos/acme/cli/releases/tags/cli%2Fv1.2.4 ] || { echo "wrong path $2"; exit 30; }; echo ok`, ""},
		{"never released", "v1.2.4", notFound, "::error title=Tagged but never released::v1.2.4"},
		{"unknown", "v1.2.4", `echo 'gh: Bad Gateway (HTTP 502)' >&2; exit 1`, "::error title=Release state unknown::"},
		{"unknown without a message", "v1.2.4", `exit 1`, "::error title=Release state unknown::Cannot read the release of v1.2.4: no answer"},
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

// The feature tagged without a release is still missing after the next merge.
func TestReleaseWithoutAVersionStaysRedUntilTheLastTagIsReleased(t *testing.T) {
	history := newReleaseHistory(t)
	history.commit("feat: export", "export.go")
	history.git("tag", "v1.2.4")
	history.commit("docs: export", "README.md")
	lookups := filepath.Join(t.TempDir(), "lookups")
	decision, output, err := history.decide("v1.2.4", `echo >> '`+lookups+`'; `+notFound)
	if err == nil || decision != "" || !strings.Contains(output, "::error title=Tagged but never released::v1.2.4") {
		t.Fatalf("decision = %q, %v\n%s", decision, err, output)
	}
	if waits := strings.Count(output, "slept 30"); waits != 19 {
		t.Errorf("waited %d times for a release in progress, want 19", waits)
	}
	if asked, err := os.ReadFile(lookups); err != nil || len(asked) != 20 {
		t.Errorf("looked %d times, want 20: the last wait must be followed by a lookup (%v)", len(asked), err)
	}

	// Nobody is still publishing a tag from last week.
	old := newReleaseHistory(t)
	old.gitAt(time.Now().Add(-7*24*time.Hour), "tag", "-a", "-m", "v1.2.4", "v1.2.4")
	old.commit("docs: export", "README.md")
	_, output, err = old.decide("v1.2.4", notFound)
	if waits := strings.Count(output, "slept 30"); err == nil || waits != 2 {
		t.Errorf("waited %d times for an old tag, want 2: %v\n%s", waits, err, output)
	}
}

// A release may live elsewhere by design; the code check still applies.
func TestReleaseWithoutAVersionSkipsTheLookupForTagsWithoutPublicReleases(t *testing.T) {
	history := newReleaseHistory(t)
	history.git("tag", "v1.2.4")
	history.commit("docs: export", "README.md")
	elsewhere := map[string]string{"PUBLIC_RELEASES": "false"}
	if decision, output, err := history.decideWith("v1.2.4", notFound, elsewhere); err != nil || decision != "" || strings.Contains(output, "slept") {
		t.Fatalf("decision = %q, %v\n%s", decision, err, output)
	}
	history.commit("Add export", "export.go")
	if _, output, err := history.decideWith("v1.2.4", notFound, elsewhere); err == nil || !strings.Contains(output, "changes export.go") {
		t.Fatalf("%v\n%s", err, output)
	}
}

func TestReleaseWithoutAVersionFailsWhenGitCannotCompare(t *testing.T) {
	history := newReleaseHistory(t)
	history.git("tag", "v1.2.4")
	history.commit("Add export", "export.go")
	for _, verb := range []string{"diff", "diff-tree", "rev-list"} {
		brokenGit := map[string]string{"git": `[ "$1" != ` + verb + ` ] || exit 128; PATH="$REAL_PATH" exec git "$@"`}
		if decision, output, err := history.decideWith("v1.2.4", released, brokenGit); err == nil || decision != "" {
			t.Errorf("git %s failed: decision = %q, %v\n%s", verb, decision, err, output)
		}
	}
}

func TestReleaseWithoutAVersionPassesWhenARevertRestoresTheReleasedCode(t *testing.T) {
	history := newReleaseHistory(t)
	history.commit("feat: export", "export.go")
	history.git("tag", "v1.2.4")
	history.commit("Add more", "export.go", "more.go")
	history.git("revert", "--no-edit", "HEAD")
	if decision, output, err := history.decide("v1.2.4", released); err != nil || decision != notReleasable {
		t.Fatalf("decision = %q, %v\n%s", decision, err, output)
	}
}

// The unreleased code is still there after a deliberate commit moves it.
func TestReleaseWithoutAVersionFollowsCodeMovedByADeliberateCommit(t *testing.T) {
	for name, move := range map[string]struct {
		from string
		by   func(releaseHistory)
	}{
		"to a new file": {"export.go", func(history releaseHistory) {
			history.git("mv", "export.go", "moved.go")
			history.git("commit", "-q", "-m", "refactor: move")
		}},
		"to an existing file": {"a.go", func(history releaseHistory) {
			history.git("checkout", "-q", "v1.2.4", "--", "a.go")
			history.commit("refactor: move", "c.go")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			history := newReleaseHistory(t)
			history.commit("feat: start", "a.go", "c.go")
			history.git("tag", "v1.2.4")
			// One file only, so that nothing it changed still differs after the move.
			history.commit("Add export", move.from)
			move.by(history)
			if decision, output, err := history.decide("v1.2.4", released); err == nil || decision != "" || !strings.Contains(output, `"Add export" changes `+move.from) {
				t.Fatalf("decision = %q, %v\n%s", decision, err, output)
			}
		})
	}
}

func TestReleaseWithoutAVersionReportsARenameAndARootCommit(t *testing.T) {
	history := newReleaseHistory(t)
	history.commit("feat: export", "export.go")
	history.git("tag", "v1.2.4")
	history.git("mv", "export.go", "export_test.go")
	history.git("commit", "-q", "-m", "Move it")
	if _, output, err := history.decide("v1.2.4", released); err == nil || !strings.Contains(output, `"Move it" changes export.go`) {
		t.Fatalf("shipped code renamed into a test: %v\n%s", err, output)
	}

	history.git("switch", "-q", "--orphan", "fresh")
	history.commit("Start over", "main.go")
	if _, output, err := history.decide("", released); err == nil || !strings.Contains(output, `"Start over" changes main.go`) {
		t.Fatalf("a root commit: %v\n%s", err, output)
	}
}

func TestReleaseWithoutAVersionPrintsHostileTitlesAsText(t *testing.T) {
	history := newReleaseHistory(t)
	history.git("tag", "v1.2.3")
	history.commit("Add\r::warning::100%0Afake $(touch pwned)", "a.go")
	for range 11 {
		history.commit("Add more", "a.go", "b.go")
		history.commit("Take it back", "b.go")
	}
	history.git("commit", "-q", "--amend", "-m", "Add\r::warning::100%0Afake $(touch pwned)")
	_, output, err := history.decide("v1.2.3", released)
	if err == nil || strings.ContainsAny(output, "\r") || !strings.Contains(output, `"Add ::warning::100%250Afake $(touch pwned)" changes`) {
		t.Fatalf("%v\n%q", err, output)
	}
	if strings.Count(output, `" changes `) != 10 || !strings.Contains(output, "and 13 more") {
		t.Errorf("the list must stop at ten commits:\n%s", output)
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
		`        id: no_publication
        if: ${{ github.ref == 'refs/heads/main' && github.ref_type != 'tag' && steps.resolved_bump.outputs.new_version == '' && steps.retry_native_tag.outputs.tag == '' && steps.retry_native_tag.outputs.already_published != 'true' }}
        shell: bash
        env:
          GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}
          REPO: ${{ github.repository }}
          LATEST_TAG: ${{ steps.previous_tag.outputs.latest_tag }}
          PUBLIC_RELEASES: ${{ inputs.tags_have_public_releases }}
        run: |
          set -euo pipefail
`,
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
