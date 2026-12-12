package go_ci_action

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Re-running an older main run checks out that run's commit while the fetched
// tags are current. Before strongo/cicd#122 the resolver took its baseline from
// the newest tag anywhere in the repository, so the re-run tagged older code
// with a newer version, or a released commit with a second version. These cases
// run the exact "Resolve configured default bump" script against a real Git
// history and check what it would hand to "Determine and push guarded tag".
func TestGoCIWorkflowBumpPublishesNothingForAReRunOfOlderOrReleasedCode(t *testing.T) {
	t.Parallel()
	script := goCIWorkflowRunBlock(t, "Resolve configured default bump")

	for _, tc := range []struct {
		name     string
		head     string // commit to check out: "a", "b" or "c"
		tagB     bool   // whether commit b carries backend/v0.1.0
		proposed string // git-cliff's bumped version
		want     string // the whole GITHUB_OUTPUT; "" when nothing is published
	}{
		{name: "older commit re-run after a newer release", head: "a", tagB: true, proposed: "backend/v0.1.1", want: ""},
		{name: "released commit re-run", head: "b", tagB: true, proposed: "backend/v0.1.1", want: ""},
		{name: "new commit on top of the release", head: "c", tagB: true, proposed: "backend/v0.2.0",
			want: "previous_version=0.1.0\nnew_version=0.2.0\nnew_tag=backend/v0.2.0\nprevious_tag=backend/v0.1.0\n"},
		{name: "new commit on top of the release, default bump", head: "c", tagB: true, proposed: "backend/v0.1.0",
			want: "previous_version=0.1.0\nnew_version=0.1.1\nnew_tag=backend/v0.1.1\nprevious_tag=backend/v0.1.0\n"},
		{name: "first release", head: "a", tagB: false, proposed: "backend/v0.0.0",
			want: "previous_version=0.0.0\nnew_version=0.0.1\nnew_tag=backend/v0.0.1\nprevious_tag=\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			git := func(args ...string) string {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(),
					"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
					"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
					"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
				}
				return strings.TrimSpace(string(out))
			}
			git("init", "-q", "-b", "main")
			commits := map[string]string{}
			for _, name := range []string{"a", "b", "c"} {
				git("commit", "-q", "--allow-empty", "-m", "feat: "+name)
				commits[name] = git("rev-parse", "HEAD")
			}
			if tc.tagB {
				git("tag", "backend/v0.1.0", commits["b"])
			}
			git("checkout", "-q", "--detach", commits[tc.head])

			outputPath := filepath.Join(t.TempDir(), "github_output")
			if err := os.WriteFile(outputPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := runBash(dir, script, map[string]string{
				"PROPOSED_VERSION": tc.proposed,
				"PREFIX":           "backend/v",
				"DEFAULT_BUMP":     "patch",
				"GITHUB_OUTPUT":    outputPath,
			})
			if err != nil {
				t.Fatalf("resolver failed: %v\n%s", err, out)
			}
			written, err := os.ReadFile(outputPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(written) != tc.want {
				t.Fatalf("GITHUB_OUTPUT = %q, want %q\nlog:\n%s", written, tc.want, out)
			}
		})
	}
}

// A Git lookup that fails must fail the step. Read through process
// substitution, a failed `git tag` used to look like "no tags" and produced a
// first release.
func TestGoCIWorkflowBumpFailsWhenGitLookupFails(t *testing.T) {
	t.Parallel()
	script := goCIWorkflowRunBlock(t, "Resolve configured default bump")
	outputPath := filepath.Join(t.TempDir(), "github_output")
	if err := os.WriteFile(outputPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	notARepository := t.TempDir()
	out, err := runBash(notARepository, script, map[string]string{
		"PROPOSED_VERSION":        "v0.0.0",
		"PREFIX":                  "v",
		"DEFAULT_BUMP":            "patch",
		"GITHUB_OUTPUT":           outputPath,
		"GIT_CEILING_DIRECTORIES": filepath.Dir(notARepository),
	})
	if err == nil {
		t.Fatalf("resolver succeeded outside a Git repository\n%s", out)
	}
	if written, _ := os.ReadFile(outputPath); len(written) != 0 {
		t.Fatalf("resolver wrote %q after a failed Git lookup", written)
	}
}

// git-cliff-action pastes `args` into shell source unquoted, so an unquoted
// `\.` reaches git-cliff as a wildcard `.`. The pattern must stay quoted, with
// literal separators that survive the shell either way.
func TestGoCIWorkflowGitCliffTagPatternIsShellQuoted(t *testing.T) {
	t.Parallel()
	want := `--tag-pattern '^${{ inputs.tag_prefix }}[0-9]+[.][0-9]+[.][0-9]+$'`
	if !strings.Contains(readGoCIWorkflow(t), want) {
		t.Fatalf("workflow.yml must pass git-cliff %s", want)
	}
}
