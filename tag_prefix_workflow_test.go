package go_ci_action

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// strongo/cicd#124. tag_prefix is caller text. It used to reach git-cliff as
// raw regex pasted into shell source, so "tools.v2/v" also matched
// "toolsXv2/v1.2.3" and a prefix containing ' broke the step. Release-tag
// checks also accepted v01.2.3, which is not SemVer. These tests run the
// workflows' own shell steps, and rebuild git-cliff's argument vector the way
// orhun/git-cliff-action does: by pasting `args` into bash source.

// cliffWorkflow describes one workflow's git-cliff pipeline.
type cliffWorkflow struct {
	name string
	text func(t *testing.T) string
	// runBlock extracts a named step's bash run block.
	runBlock func(t *testing.T, step string) string
	// previousTagStep, when set, runs before git-cliff and supplies
	// steps.previous_tag.outputs.* (release.yml only).
	previousTagStep string
}

var (
	goBumpCliffWorkflow  = cliffWorkflow{name: "workflow.yml go_bump", text: readGoCIWorkflow, runBlock: goCIWorkflowRunBlock}
	releaseCliffWorkflow = cliffWorkflow{name: "release.yml", text: readReleaseWorkflow, runBlock: releaseWorkflowRunBlock, previousTagStep: "Resolve previous release tag"}
	cliffWorkflows       = []cliffWorkflow{goBumpCliffWorkflow, releaseCliffWorkflow}
)

// cliffArgs returns the folded `args: >-` scalar of the workflow's
// "Compute next version from Git history" step, as one line.
func cliffArgs(t *testing.T, workflow string) string {
	t.Helper()
	start := strings.Index(workflow, "name: Compute next version from Git history\n")
	if start == -1 {
		t.Fatal("workflow has no \"Compute next version from Git history\" step")
	}
	rest := workflow[start:]
	const marker = "          args: >-\n"
	at := strings.Index(rest, marker)
	if at == -1 {
		t.Fatal("git-cliff step has no folded args")
	}
	var parts []string
	for _, line := range strings.Split(rest[at+len(marker):], "\n") {
		if !strings.HasPrefix(line, "            ") {
			break
		}
		parts = append(parts, strings.TrimSpace(line))
	}
	return strings.Join(parts, " ")
}

var workflowExpression = regexp.MustCompile(`\$\{\{\s*([^}]*?)\s*\}\}`)

// cliffInvocation is what git-cliff would receive in the real job.
type cliffInvocation struct {
	argv    []string          // full argument vector after bash parsing
	config  string            // generated configuration file
	outputs map[string]string // steps.previous_tag.outputs (release.yml)
}

// prepareCliff runs the workflow's real steps up to the git-cliff call:
// "Prepare git-cliff configuration", then (release.yml) "Resolve previous
// release tag" in repo, then substitutes the `args` expressions and lets bash
// parse them, exactly as git-cliff-action's `run.sh --config=... ${{ inputs.args }}`
// line does. An error means the job would fail before git-cliff ran.
func prepareCliff(t *testing.T, wf cliffWorkflow, repo, prefix string) (cliffInvocation, error) {
	t.Helper()
	runnerTemp := t.TempDir()
	out, err := runBash(t.TempDir(), wf.runBlock(t, "Prepare git-cliff configuration"), map[string]string{
		"PREFIX":      prefix,
		"RUNNER_TEMP": runnerTemp,
	})
	if err != nil {
		return cliffInvocation{}, &stepError{step: "Prepare git-cliff configuration", err: err, out: out}
	}
	config := filepath.Join(runnerTemp, "cicd-git-cliff.toml")

	outputs := map[string]string{}
	if wf.previousTagStep != "" {
		outputFile := filepath.Join(t.TempDir(), "github-output")
		out, err := runBash(repo, wf.runBlock(t, wf.previousTagStep), map[string]string{
			"PREFIX":        prefix,
			"GITHUB_OUTPUT": outputFile,
		})
		if err != nil {
			return cliffInvocation{}, &stepError{step: wf.previousTagStep, err: err, out: out}
		}
		written, err := os.ReadFile(outputFile)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(written)), "\n") {
			if key, value, ok := strings.Cut(line, "="); ok {
				outputs[key] = value
			}
		}
	}

	var unresolved []string
	args := workflowExpression.ReplaceAllStringFunc(cliffArgs(t, wf.text(t)), func(expression string) string {
		name := workflowExpression.FindStringSubmatch(expression)[1]
		if name == "inputs.tag_prefix" {
			return prefix
		}
		if key, ok := strings.CutPrefix(name, "steps.previous_tag.outputs."); ok {
			if value, ok := outputs[key]; ok {
				return value
			}
		}
		unresolved = append(unresolved, expression)
		return ""
	})
	if len(unresolved) > 0 {
		t.Fatalf("git-cliff args use expressions this test cannot resolve: %v", unresolved)
	}
	// git-cliff-action v4.9.1: `run: ${GITHUB_ACTION_PATH}/run.sh --config=${{ inputs.config }} ${{ inputs.args }}`
	// under bash, which word-splits and globs that line before run.sh (and
	// its noglob) runs; run.sh forwards "$@" to git-cliff.
	program := "printf '%s\\0' --config=" + config + " " + args
	out, err = exec.Command("bash", "-c", program).CombinedOutput()
	if err != nil {
		return cliffInvocation{}, &stepError{step: "Compute next version from Git history (bash parsing args)", err: err, out: out}
	}
	argv := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	return cliffInvocation{argv: argv, config: config, outputs: outputs}, nil
}

// runGitCliff runs the real git-cliff with the invocation's arguments in repo
// and returns the proposed version.
func runGitCliff(t *testing.T, repo string, invocation cliffInvocation) string {
	t.Helper()
	cmd := exec.Command("git-cliff", invocation.argv...)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git-cliff %q: %v\n%s\nconfig:\n%s", invocation.argv, err, stderr.String(), readFile(t, invocation.config))
	}
	return strings.TrimSpace(string(out))
}

type stepError struct {
	step string
	err  error
	out  []byte
}

func (e *stepError) Error() string { return e.step + ": " + e.err.Error() + "\n" + string(e.out) }

// effectiveTagPattern is the regex git-cliff matches tags with: the
// --tag-pattern argument when given, else the configuration's
// [git] tag_pattern.
func (c cliffInvocation) effectiveTagPattern(t *testing.T) string {
	t.Helper()
	for i, arg := range c.argv {
		if arg == "--tag-pattern" && i+1 < len(c.argv) {
			return c.argv[i+1]
		}
		if value, ok := strings.CutPrefix(arg, "--tag-pattern="); ok {
			return value
		}
	}
	section := ""
	for _, line := range strings.Split(readFile(t, c.config), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") && !strings.Contains(line, "=") {
			section = line
			continue
		}
		if value, ok := strings.CutPrefix(line, "tag_pattern = "); ok && section == "[git]" {
			// A TOML basic string uses the same escapes as a Go quoted string
			// for everything this workflow writes (\\ and \").
			pattern, err := strconv.Unquote(value)
			if err != nil {
				t.Fatalf("tag_pattern is not a valid basic string: %s: %v", value, err)
			}
			return pattern
		}
	}
	t.Fatalf("git-cliff gets no tag pattern: no --tag-pattern argument and no [git] tag_pattern in\n%s", readFile(t, c.config))
	return ""
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// tagRepo creates a repository with a first commit carrying tags and an
// untagged HEAD commit.
func tagRepo(t *testing.T, tags ...string) string {
	t.Helper()
	return historyRepo(t, tags)
}

// historyRepo creates one "feat:" commit per entry of tagsPerCommit, tagged
// with that entry's tags, then an untagged "feat: head" commit as HEAD.
func historyRepo(t *testing.T, tagsPerCommit ...[]string) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	git("init", "-q", "-b", "main")
	for i, tags := range tagsPerCommit {
		git("commit", "-q", "--allow-empty", "-m", "feat: commit "+strconv.Itoa(i))
		for _, tag := range tags {
			git("tag", tag)
		}
	}
	git("commit", "-q", "--allow-empty", "-m", "feat: head")
	return dir
}

// Runs without git-cliff: checks the pattern git-cliff would be given,
// using Go's regexp (same syntax as Rust's regex crate for these patterns).
func TestGitCliffTagPatternMatchesOnlyThePrefixAndSemVer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		prefix   string
		match    []string
		mismatch []string
	}{
		{prefix: "v",
			match:    []string{"v0.0.0", "v1.2.3", "v10.20.30"},
			mismatch: []string{"v01.2.3", "v1.02.3", "v1.2.03", "xv1.2.3", "v1.2.3-rc.1", "backend/v1.2.3", "v1x2x3"}},
		{prefix: "backend/v",
			match:    []string{"backend/v0.1.0", "backend/v1.2.3"},
			mismatch: []string{"backend/v01.2.3", "v1.2.3", "xbackend/v1.2.3"}},
		{prefix: "tools.v2/v",
			match:    []string{"tools.v2/v1.2.3"},
			mismatch: []string{"toolsXv2/v1.2.3", "tools.v2/v01.2.3"}},
		{prefix: "x+y/v",
			match:    []string{"x+y/v1.2.3"},
			mismatch: []string{"xxy/v1.2.3", "xy/v1.2.3"}},
		{prefix: "it's/v",
			match:    []string{"it's/v1.2.3"},
			mismatch: []string{"its/v1.2.3"}},
		{prefix: `say"hi"/v`,
			match:    []string{`say"hi"/v1.2.3`},
			mismatch: []string{"sayhi/v1.2.3"}},
	} {
		for _, wf := range cliffWorkflows {
			t.Run(wf.name+"/"+tc.prefix, func(t *testing.T) {
				t.Parallel()
				invocation, err := prepareCliff(t, wf, tagRepo(t), tc.prefix)
				if err != nil {
					t.Fatal(err)
				}
				pattern := invocation.effectiveTagPattern(t)
				re, err := regexp.Compile(pattern)
				if err != nil {
					t.Fatalf("tag pattern %q does not compile: %v", pattern, err)
				}
				for _, tag := range tc.match {
					if !re.MatchString(tag) {
						t.Errorf("tag pattern %q does not match release tag %q", pattern, tag)
					}
				}
				for _, tag := range tc.mismatch {
					if re.MatchString(tag) {
						t.Errorf("tag pattern %q matches non-release tag %q", pattern, tag)
					}
				}
			})
		}
	}
}

// A prefix that cannot form a Git tag name (here, one with a newline) must
// fail configuration instead of writing a broken TOML file.
func TestGitCliffConfigurationRejectsAnInvalidTagPrefix(t *testing.T) {
	t.Parallel()
	for _, wf := range cliffWorkflows {
		t.Run(wf.name, func(t *testing.T) {
			t.Parallel()
			out, err := runBash(t.TempDir(), wf.runBlock(t, "Prepare git-cliff configuration"), map[string]string{
				"PREFIX":      "v\nfeatures_always_bump_minor = false\n",
				"RUNNER_TEMP": t.TempDir(),
			})
			if err == nil {
				t.Fatalf("configuration accepted a prefix containing a newline\n%s", out)
			}
		})
	}
}

// End to end with the real git-cliff (the version both workflows pin), when
// it is installed. The proposed version must come from the right baseline.
func TestGitCliffProposesFromTheRightBaselineForAnyPrefix(t *testing.T) {
	if _, err := exec.LookPath("git-cliff"); err != nil {
		t.Skip("git-cliff not on PATH; TestGitCliffTagPatternMatchesOnlyThePrefixAndSemVer covers the pattern without it")
	}
	t.Parallel()
	for _, tc := range []struct {
		name   string
		prefix string
		tags   [][]string // tags per commit; HEAD adds one more "feat:" commit
		want   string
	}{
		{name: "v unchanged", prefix: "v", tags: [][]string{{"v0.5.0"}}, want: "v0.6.0"},
		{name: "backend/v unchanged", prefix: "backend/v", tags: [][]string{{"backend/v0.1.0"}}, want: "backend/v0.2.0"},
		// git sorts v2.05.0 above v1.2.0, and it is the newer commit's tag.
		{name: "leading-zero tag is not a baseline", prefix: "v", tags: [][]string{{"v1.2.0"}, {"v2.05.0"}}, want: "v1.3.0"},
		{name: "regex metacharacters are literal", prefix: "tools.v2/v", tags: [][]string{{"tools.v2/v1.2.0"}, {"toolsXv2/v5.0.0"}}, want: "tools.v2/v1.3.0"},
		{name: "plus and parentheses are literal", prefix: "x+(y)/v", tags: [][]string{{"x+(y)/v1.2.0"}, {"xxy/v5.0.0"}}, want: "x+(y)/v1.3.0"},
		{name: "single quote in prefix", prefix: "it's/v", tags: [][]string{{"it's/v1.2.0"}}, want: "it's/v1.3.0"},
		{name: "double quote in prefix", prefix: `say"hi"/v`, tags: [][]string{{`say"hi"/v1.2.0`}}, want: `say"hi"/v1.3.0`},
	} {
		for _, wf := range cliffWorkflows {
			t.Run(wf.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				repo := historyRepo(t, tc.tags...)
				invocation, err := prepareCliff(t, wf, repo, tc.prefix)
				if err != nil {
					t.Fatal(err)
				}
				if got := runGitCliff(t, repo, invocation); got != tc.want {
					t.Fatalf("git-cliff proposed %q, want %q\nargv: %q\nconfig:\n%s", got, tc.want, invocation.argv, readFile(t, invocation.config))
				}
			})
		}
	}
}

// tag_prefix may reach a run step only through env, never as ${{ }} pasted
// into shell source or into git-cliff-action's args.
func TestTagPrefixReachesShellOnlyThroughEnv(t *testing.T) {
	t.Parallel()
	envAssignment := regexp.MustCompile(`^[A-Z_]+: \$\{\{ inputs\.tag_prefix \}\}$`)
	for _, wf := range cliffWorkflows {
		for number, line := range strings.Split(wf.text(t), "\n") {
			if !strings.Contains(line, "inputs.tag_prefix") {
				continue
			}
			trimmed := strings.TrimSpace(line)
			if envAssignment.MatchString(trimmed) || strings.HasPrefix(trimmed, "group: ") {
				continue
			}
			t.Errorf("%s:%d uses tag_prefix outside an env assignment: %s", wf.name, number+1, trimmed)
		}
	}
}

// go_bump's resolver: a leading-zero tag is neither the release baseline,
// nor a release on HEAD, nor an acceptable proposed version.
func TestGoCIWorkflowBumpIgnoresLeadingZeroTags(t *testing.T) {
	t.Parallel()
	script := goCIWorkflowRunBlock(t, "Resolve configured default bump")
	for _, tc := range []struct {
		name     string
		prefix   string
		tagsA    []string // on the first commit
		tagsB    []string // on the second commit
		tagsHEAD []string // on HEAD, the third commit
		proposed string
		want     string
	}{
		{name: "v unchanged", prefix: "v", tagsA: []string{"v1.0.0"}, proposed: "v1.1.0",
			want: "previous_version=1.0.0\nnew_version=1.1.0\nnew_tag=v1.1.0\nprevious_tag=v1.0.0\n"},
		{name: "backend/v unchanged", prefix: "backend/v", tagsA: []string{"backend/v1.0.0"}, proposed: "backend/v1.1.0",
			want: "previous_version=1.0.0\nnew_version=1.1.0\nnew_tag=backend/v1.1.0\nprevious_tag=backend/v1.0.0\n"},
		{name: "metacharacter prefix is literal", prefix: "tools.v2/v", tagsA: []string{"tools.v2/v1.0.0"}, tagsB: []string{"toolsXv2/v5.0.0"}, proposed: "tools.v2/v1.1.0",
			want: "previous_version=1.0.0\nnew_version=1.1.0\nnew_tag=tools.v2/v1.1.0\nprevious_tag=tools.v2/v1.0.0\n"},
		{name: "single quote prefix", prefix: "it's/v", tagsA: []string{"it's/v1.0.0"}, proposed: "it's/v1.1.0",
			want: "previous_version=1.0.0\nnew_version=1.1.0\nnew_tag=it's/v1.1.0\nprevious_tag=it's/v1.0.0\n"},
		// git sorts v2.05.0 above v1.9.0.
		{name: "leading-zero tag is not the baseline", prefix: "v", tagsA: []string{"v1.9.0"}, tagsB: []string{"v2.05.0"}, proposed: "v1.10.0",
			want: "previous_version=1.9.0\nnew_version=1.10.0\nnew_tag=v1.10.0\nprevious_tag=v1.9.0\n"},
		{name: "a lone leading-zero tag is no release", prefix: "v", tagsA: []string{"v01.2.3"}, proposed: "v0.1.0",
			want: "previous_version=0.0.0\nnew_version=0.1.0\nnew_tag=v0.1.0\nprevious_tag=\n"},
		{name: "leading-zero tag on HEAD is not a release", prefix: "v", tagsA: []string{"v1.0.0"}, tagsHEAD: []string{"v0.01.0"}, proposed: "v1.1.0",
			want: "previous_version=1.0.0\nnew_version=1.1.0\nnew_tag=v1.1.0\nprevious_tag=v1.0.0\n"},
		{name: "leading-zero proposal falls back to default bump", prefix: "v", tagsA: []string{"v1.0.0"}, proposed: "v01.1.0",
			want: "previous_version=1.0.0\nnew_version=1.0.1\nnew_tag=v1.0.1\nprevious_tag=v1.0.0\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(),
					"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
					"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
					"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
				}
			}
			git("init", "-q", "-b", "main")
			for _, tags := range [][]string{tc.tagsA, tc.tagsB, tc.tagsHEAD} {
				git("commit", "-q", "--allow-empty", "-m", "feat: x")
				for _, tag := range tags {
					git("tag", tag)
				}
			}
			outputPath := filepath.Join(t.TempDir(), "github_output")
			if err := os.WriteFile(outputPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := runBash(dir, script, map[string]string{
				"PROPOSED_VERSION": tc.proposed,
				"PREFIX":           tc.prefix,
				"DEFAULT_BUMP":     "patch",
				"GITHUB_OUTPUT":    outputPath,
			})
			if err != nil {
				t.Fatalf("resolver failed: %v\n%s", err, out)
			}
			if written := readFile(t, outputPath); written != tc.want {
				t.Fatalf("GITHUB_OUTPUT = %q, want %q\nlog:\n%s", written, tc.want, out)
			}
		})
	}
}

// release.yml's "Resolve previous release tag": a leading-zero tag is not the
// baseline, and the range handed to git-cliff survives bash for any prefix.
func TestReleaseWorkflowPreviousTagIgnoresLeadingZeroAndQuotesRange(t *testing.T) {
	t.Parallel()
	script := releaseWorkflowRunBlock(t, "Resolve previous release tag")
	for _, tc := range []struct {
		name, prefix, wantLatest, wantPrevious string
		tags                                   []string
	}{
		{name: "v unchanged", prefix: "v", tags: []string{"v1.0.0"}, wantLatest: "v1.0.0", wantPrevious: "1.0.0"},
		{name: "backend/v unchanged", prefix: "backend/v", tags: []string{"backend/v0.1.0"}, wantLatest: "backend/v0.1.0", wantPrevious: "0.1.0"},
		// git sorts v2.05.0 above v1.9.0.
		{name: "leading-zero tag is not the baseline", prefix: "v", tags: []string{"v1.9.0", "v2.05.0"}, wantLatest: "v1.9.0", wantPrevious: "1.9.0"},
		{name: "a lone leading-zero tag is no release", prefix: "v", tags: []string{"v01.2.3"}, wantLatest: "", wantPrevious: "0.0.0"},
		{name: "single quote prefix", prefix: "it's/v", tags: []string{"it's/v1.0.0"}, wantLatest: "it's/v1.0.0", wantPrevious: "1.0.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := tagRepo(t, tc.tags...)
			outputFile := filepath.Join(t.TempDir(), "github-output")
			out, err := runBash(repo, script, map[string]string{"PREFIX": tc.prefix, "GITHUB_OUTPUT": outputFile})
			if err != nil {
				t.Fatalf("resolve previous release tag: %v\n%s", err, out)
			}
			if got := githubOutput(t, outputFile, "latest_tag"); got != tc.wantLatest {
				t.Fatalf("latest_tag = %q, want %q", got, tc.wantLatest)
			}
			if got := githubOutput(t, outputFile, "previous_version"); got != tc.wantPrevious {
				t.Fatalf("previous_version = %q, want %q", got, tc.wantPrevious)
			}
			wantRange := tc.wantLatest + "..HEAD"
			if tc.wantLatest == "" { // cold start: the synthetic local baseline
				wantRange = tc.prefix + "0.0.0..HEAD"
			}
			if got := githubOutput(t, outputFile, "range"); got != wantRange {
				t.Fatalf("range = %q, want %q", got, wantRange)
			}
			// range_arg is pasted into bash source by git-cliff-action.
			parsed, err := exec.Command("bash", "-c", "printf '%s' "+githubOutput(t, outputFile, "range_arg")).CombinedOutput()
			if err != nil || string(parsed) != wantRange {
				t.Fatalf("range_arg parses to %q (%v), want %q", parsed, err, wantRange)
			}
		})
	}
}

// release.yml's "Resolve configured default bump" must not accept a
// leading-zero proposal as the next version.
func TestReleaseWorkflowBumpRejectsLeadingZeroProposal(t *testing.T) {
	t.Parallel()
	outputFile := filepath.Join(t.TempDir(), "github-output")
	if err := os.WriteFile(outputFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runBash(t.TempDir(), releaseWorkflowRunBlock(t, "Resolve configured default bump"), map[string]string{
		"PROPOSED_VERSION": "v01.1.0",
		"PREFIX":           "v",
		"DEFAULT_BUMP":     "false",
		"LATEST_TAG":       "v1.0.0",
		"PREVIOUS_VERSION": "1.0.0",
		"COLD_START":       "false",
		"GITHUB_OUTPUT":    outputFile,
	})
	if err != nil {
		t.Fatalf("resolver failed: %v\n%s", err, out)
	}
	if written := readFile(t, outputFile); written != "" {
		t.Fatalf("resolver published %q for the non-SemVer proposal v01.1.0", written)
	}
}

// A failed tag lookup in "Resolve previous release tag" must fail the step.
// Read through process substitution, it looked like "no tags" and started a
// cold-start first release beside the real ones (the go_bump twin of this was
// fixed in strongo/cicd#123).
func TestReleaseWorkflowPreviousTagFailsWhenGitLookupFails(t *testing.T) {
	t.Parallel()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := "#!/bin/sh\nif [ \"$1\" = tag ] && [ \"$2\" = --list ]; then echo 'fatal: simulated lookup failure' >&2; exit 128; fi\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	outputFile := filepath.Join(t.TempDir(), "github-output")
	if err := os.WriteFile(outputFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runBash(tagRepo(t, "v1.0.0"), releaseWorkflowRunBlock(t, "Resolve previous release tag"), map[string]string{
		"PATH":          bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"PREFIX":        "v",
		"GITHUB_OUTPUT": outputFile,
	})
	if err == nil {
		t.Fatalf("step succeeded although the tag lookup failed\n%s", out)
	}
	if written := readFile(t, outputFile); written != "" {
		t.Fatalf("step wrote %q after a failed tag lookup", written)
	}
}
