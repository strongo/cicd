package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/strongo/go-ci-action/internal/civalidation"
)

type compatibilityRoundTrip func(*http.Request) (*http.Response, error)

func (fn compatibilityRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestJSONCompatibilityCreatedReceiptBytesAndPermissions(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("fixture git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--quiet", "--allow-empty", "-m", "fixture")
	sha, tree := git("rev-parse", "HEAD"), git("rev-parse", "HEAD^{tree}")
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "CI_POLICY_") {
			t.Setenv(name, "")
		}
	}
	output := filepath.Join(dir, "receipt.json")
	for name, value := range map[string]string{
		"GITHUB_API_URL": "https://fixture.invalid", "GITHUB_TOKEN": "fixture", "GITHUB_REPOSITORY": "fixture/repo",
		"CI_RECEIPT_PR_NUMBER": "7", "CI_RECEIPT_RUN_ID": "77", "CI_RECEIPT_RUN_ATTEMPT": "2", "CI_RECEIPT_CHECKOUT_DIR": dir,
		"CI_RECEIPT_EXPECTED_CHECKOUT_SHA": sha, "CI_RECEIPT_PR_HEAD_REF": "<>&\u2028\u2029雪\xff", "CI_RECEIPT_PR_HEAD_SHA": sha,
		"CI_RECEIPT_WORKFLOW_REVISION": "fixture/reusable@sha", "CI_RECEIPT_LINT_CONCLUSION": "success", "CI_RECEIPT_TEST_CONCLUSION": "success",
		"CI_RECEIPT_OUTPUT": output, "CI_POLICY_ALLOWED_IMPORTS": "<>&", "CI_POLICY_FORBIDDEN_IMPORTS": "forbidden/*", "CI_POLICY_RUNS_ON": ` {"z":1e2,"group":"<>&"} `,
	} {
		t.Setenv(name, value)
	}
	previous := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = previous })
	http.DefaultClient = &http.Client{Transport: compatibilityRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://fixture.invalid/repos/fixture/repo/actions/runs/77" {
			t.Errorf("unexpected fixture request %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"workflow_id":31}`))}, nil
	})}
	policy, err := civalidation.PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(canonical)
	want, err := json.MarshalIndent(civalidation.Receipt{
		Schema: 1, Repository: "fixture/repo", PullRequest: civalidation.PullRequest{Number: 7, HeadRef: os.Getenv("CI_RECEIPT_PR_HEAD_REF"), HeadSHA: sha},
		Checkout: civalidation.Checkout{SHA: sha, Tree: tree}, Workflow: civalidation.Workflow{Revision: "fixture/reusable@sha", RunID: 77, RunAttempt: 2, WorkflowID: 31},
		Policy: civalidation.PolicyBinding{Digest: "sha256:" + hex.EncodeToString(hash[:])}, RequiredJobs: map[string]string{"go_test_build": "success", "go_lint": "success"},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	create()
	got, err := os.ReadFile(output)
	if err != nil || !bytes.Equal(got, append(want, '\n')) {
		t.Fatalf("receipt=%q/%v want=%q", got, err, want)
	}
	info, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("receipt permissions=%v", info.Mode())
	}
}
