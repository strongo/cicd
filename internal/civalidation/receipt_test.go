package civalidation

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	testRepository   = "owner/repository"
	testLandedSHA    = "1111111111111111111111111111111111111111"
	testLandedTree   = "2222222222222222222222222222222222222222"
	testHeadSHA      = "3333333333333333333333333333333333333333"
	testCheckoutSHA  = "5555555555555555555555555555555555555555"
	testWorkflowSHA  = "6666666666666666666666666666666666666666"
	testPolicyDigest = "sha256:7777777777777777777777777777777777777777777777777777777777777777"
)

func TestPolicyDigestNormalizesTypedInputs(t *testing.T) {
	setMinimumPolicyEnvironment(t)
	t.Setenv("CI_POLICY_MIN_TEST_COVERAGE_PERCENT", "75.50")
	first, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	firstDigest, err := PolicyDigest(first)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("CI_POLICY_MIN_TEST_COVERAGE_PERCENT", "151/2")
	second, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	secondDigest, err := PolicyDigest(second)
	if err != nil {
		t.Fatal(err)
	}
	if firstDigest != secondDigest {
		t.Fatalf("equivalent numeric policies differ: %s != %s", firstDigest, secondDigest)
	}

	second.GoVersion = "1.28.0"
	changedDigest, err := PolicyDigest(second)
	if err != nil {
		t.Fatal(err)
	}
	if changedDigest == firstDigest {
		t.Fatal("changed validation input retained the same policy digest")
	}
}

func TestResolveReusesOneAuthenticatedExactReceipt(t *testing.T) {
	fixture := newResolveFixture(t)
	decision, err := resolveFixture(t, fixture)
	if err != nil {
		t.Fatal(err)
	}
	if !decision.Reuse || decision.ReceiptRunID != 123 {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResolveReusesReceiptAfterPostMergeBaseDrift(t *testing.T) {
	fixture := newResolveFixture(t)
	// GitHub's pull-request API reports the current base ref. Once the PR has
	// landed, that SHA is the landed main commit (or a newer main commit), not
	// the pre-merge SHA observed by the pull-request validation run. The target
	// branch and exact landed tree provide the stable post-merge binding.
	fixture.pulls[0]["base"].(map[string]any)["sha"] = testLandedSHA

	decision, err := resolveFixture(t, fixture)
	if err != nil {
		t.Fatal(err)
	}
	if !decision.Reuse || decision.ReceiptRunID != 123 {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResolveRefusesEveryUnprovedBoundary(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*resolveFixtureData)
		want   string
	}{
		{name: "missing associated pull request", mutate: func(f *resolveFixtureData) { f.pulls = []map[string]any{} }, want: "found 0"},
		{name: "ambiguous associated pull requests", mutate: func(f *resolveFixtureData) { f.pulls = append(f.pulls, cloneMap(f.pulls[0])) }, want: "found 2"},
		{name: "fork pull request", mutate: func(f *resolveFixtureData) {
			f.pulls[0]["head"].(map[string]any)["repo"] = map[string]any{"full_name": "fork/repository"}
		}, want: "found 0"},
		{name: "wrong target branch", mutate: func(f *resolveFixtureData) { f.pulls[0]["base"].(map[string]any)["ref"] = "release" }, want: "found 0"},
		{name: "no successful workflow run", mutate: func(f *resolveFixtureData) { f.runs["workflow_runs"] = []map[string]any{}; f.runs["total_count"] = 0 }, want: "receipt, found 0"},
		{name: "run head branch mismatch", mutate: func(f *resolveFixtureData) {
			f.runs["workflow_runs"].([]map[string]any)[0]["head_branch"] = "other"
		}, want: "receipt, found 0"},
		{name: "expired receipt", mutate: func(f *resolveFixtureData) { f.artifacts[123]["artifacts"].([]map[string]any)[0]["expired"] = true }, want: "receipt, found 0"},
		{name: "ambiguous receipts", mutate: addSecondReceiptCandidate, want: "receipt, found 2"},
		{name: "artifact digest mismatch", mutate: func(f *resolveFixtureData) {
			f.artifacts[123]["artifacts"].([]map[string]any)[0]["digest"] = "sha256:" + strings.Repeat("0", 64)
		}, want: "digest mismatch"},
		{name: "repository mismatch", mutate: func(f *resolveFixtureData) { f.receipt.Repository = "other/repository"; f.rebuildArchive(t) }, want: "repository mismatch"},
		{name: "head mismatch", mutate: func(f *resolveFixtureData) {
			f.receipt.PullRequest.HeadSHA = strings.Repeat("8", 40)
			f.rebuildArchive(t)
		}, want: "pull request identity mismatch"},
		{name: "landed tree mismatch", mutate: func(f *resolveFixtureData) { f.receipt.Checkout.Tree = strings.Repeat("8", 40); f.rebuildArchive(t) }, want: "landed tree mismatch"},
		{name: "workflow revision mismatch", mutate: func(f *resolveFixtureData) {
			f.receipt.Workflow.Revision = strings.Repeat("8", 40)
			f.rebuildArchive(t)
		}, want: "workflow identity mismatch"},
		{name: "workflow run mismatch", mutate: func(f *resolveFixtureData) { f.receipt.Workflow.RunID = 999; f.rebuildArchive(t) }, want: "workflow identity mismatch"},
		{name: "validation policy mismatch", mutate: func(f *resolveFixtureData) {
			f.receipt.Policy.Digest = "sha256:" + strings.Repeat("8", 64)
			f.rebuildArchive(t)
		}, want: "validation policy mismatch"},
		{name: "lint was not successful", mutate: func(f *resolveFixtureData) { f.receipt.RequiredJobs["go_lint"] = "failure"; f.rebuildArchive(t) }, want: "job conclusions"},
		{name: "extra unrecognized conclusion", mutate: func(f *resolveFixtureData) { f.receipt.RequiredJobs["other"] = "success"; f.rebuildArchive(t) }, want: "job conclusions"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResolveFixture(t)
			tc.mutate(fixture)
			decision, err := resolveFixture(t, fixture)
			if err != nil {
				t.Fatal(err)
			}
			if decision.Reuse {
				t.Fatalf("invalid fixture was reused: %+v", decision)
			}
			if !strings.Contains(decision.Reason, tc.want) {
				t.Fatalf("reason %q does not contain %q", decision.Reason, tc.want)
			}
		})
	}
}

func TestResolveReturnsAPIFailureForFailClosedWrapper(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		http.Error(response, "denied", http.StatusForbidden)
	}))
	defer server.Close()
	_, err := Resolve(context.Background(), server.Client(), ResolveConfig{APIURL: server.URL, Token: "token", Repository: testRepository, LandedSHA: testLandedSHA, LandedTree: testLandedTree, TargetBranch: "main", CurrentRunID: 456, WorkflowRevision: testWorkflowSHA, PolicyDigest: testPolicyDigest, ExactTreeReuse: true})
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("error = %v", err)
	}
}

type resolveFixtureData struct {
	t                    *testing.T
	exactTreeReuse       bool
	skipValidationOnMain bool
	waitFor              time.Duration
	// beforeRunsQuery lets a test change what GitHub reports between looks,
	// the way a finishing run does.
	beforeRunsQuery func()
	pulls           []map[string]any
	currentRun      map[string]any
	runs            map[string]any
	artifacts       map[int64]map[string]any
	archives        map[int64][]byte
	receipt         Receipt
}

func newResolveFixture(t *testing.T) *resolveFixtureData {
	t.Helper()
	receipt := Receipt{Schema: ReceiptSchema, Repository: testRepository, PullRequest: PullRequest{Number: 9, HeadRef: "feature", HeadSHA: testHeadSHA}, Checkout: Checkout{SHA: testCheckoutSHA, Tree: testLandedTree}, Workflow: Workflow{Revision: testWorkflowSHA, RunID: 123, RunAttempt: 1, WorkflowID: 77}, Policy: PolicyBinding{Digest: testPolicyDigest}, RequiredJobs: map[string]string{"go_lint": "success", "go_test_build": "success"}}
	f := &resolveFixtureData{
		t:              t,
		exactTreeReuse: true,
		pulls:          []map[string]any{{"number": 9, "merged_at": "2026-09-06T00:00:00Z", "merge_commit_sha": testLandedSHA, "base": map[string]any{"ref": "main", "sha": "4444444444444444444444444444444444444444"}, "head": map[string]any{"ref": "feature", "sha": testHeadSHA, "repo": map[string]any{"full_name": testRepository}}}},
		currentRun:     map[string]any{"id": 456, "workflow_id": 77},
		runs:           map[string]any{"total_count": 1, "workflow_runs": []map[string]any{{"id": int64(123), "workflow_id": 77, "run_attempt": 1, "event": "pull_request", "conclusion": "success", "head_branch": "feature", "head_sha": testHeadSHA, "head_repository": map[string]any{"full_name": testRepository}}}},
		artifacts:      map[int64]map[string]any{123: {"total_count": 1, "artifacts": []map[string]any{{"id": int64(321), "name": ReceiptName, "expired": false}}}},
		archives:       map[int64][]byte{}, receipt: receipt,
	}
	f.rebuildArchive(t)
	return f
}

func (f *resolveFixtureData) rebuildArchive(t *testing.T) {
	t.Helper()
	archive := receiptArchive(t, f.receipt)
	f.archives[321] = archive
	digest := sha256.Sum256(archive)
	f.artifacts[123]["artifacts"].([]map[string]any)[0]["digest"] = "sha256:" + hex.EncodeToString(digest[:])
}

func addSecondReceiptCandidate(f *resolveFixtureData) {
	second := cloneMap(f.runs["workflow_runs"].([]map[string]any)[0])
	second["id"] = int64(124)
	f.runs["workflow_runs"] = append(f.runs["workflow_runs"].([]map[string]any), second)
	f.runs["total_count"] = 2
	f.artifacts[124] = map[string]any{"total_count": 1, "artifacts": []map[string]any{{"id": int64(322), "name": ReceiptName, "expired": false, "digest": "sha256:" + strings.Repeat("9", 64)}}}
	f.archives[322] = f.archives[321]
}

func resolveFixture(t *testing.T, fixture *resolveFixtureData) (Decision, error) {
	t.Helper()
	return resolveFixtureWithPolicy(t, fixture, testPolicyDigest)
}

func resolveFixtureWithPolicy(t *testing.T, fixture *resolveFixtureData, policyDigest string) (Decision, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		path := request.URL.Path
		switch {
		case strings.Contains(path, "/commits/") && strings.HasSuffix(path, "/pulls"):
			writeFixtureJSON(t, response, fixture.pulls)
		case strings.HasSuffix(path, "/actions/runs/456"):
			writeFixtureJSON(t, response, fixture.currentRun)
		case strings.Contains(path, "/actions/workflows/77/runs"):
			if fixture.beforeRunsQuery != nil {
				fixture.beforeRunsQuery()
			}
			writeFixtureJSON(t, response, fixture.runs)
		case strings.Contains(path, "/actions/runs/") && strings.HasSuffix(path, "/artifacts"):
			parts := strings.Split(path, "/")
			var runID int64
			for index, part := range parts {
				if part == "runs" && index+1 < len(parts) {
					runID, _ = ParseInt64("run", parts[index+1])
				}
			}
			writeFixtureJSON(t, response, fixture.artifacts[runID])
		case strings.Contains(path, "/actions/artifacts/") && strings.HasSuffix(path, "/zip"):
			parts := strings.Split(path, "/")
			var artifactID int64
			for index, part := range parts {
				if part == "artifacts" && index+1 < len(parts) {
					artifactID, _ = ParseInt64("artifact", parts[index+1])
				}
			}
			response.Header().Set("Content-Type", "application/zip")
			if _, err := response.Write(fixture.archives[artifactID]); err != nil {
				t.Errorf("write artifact fixture: %v", err)
			}
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()
	return Resolve(context.Background(), server.Client(), ResolveConfig{APIURL: server.URL, Token: "token", Repository: testRepository, LandedSHA: testLandedSHA, LandedTree: testLandedTree, TargetBranch: "main", CurrentRunID: 456, WorkflowRevision: testWorkflowSHA, PolicyDigest: policyDigest, ExactTreeReuse: fixture.exactTreeReuse, SkipValidationOnMain: fixture.skipValidationOnMain, WaitFor: fixture.waitFor})
}

func receiptArchive(t *testing.T, receipt Receipt) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	file, err := writer.Create(ReceiptFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(file).Encode(receipt); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func cloneMap(value map[string]any) map[string]any {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	var clone map[string]any
	if err := json.Unmarshal(encoded, &clone); err != nil {
		panic(err)
	}
	return clone
}

func writeFixtureJSON(t *testing.T, response http.ResponseWriter, value any) {
	t.Helper()
	if err := json.NewEncoder(response).Encode(value); err != nil {
		t.Errorf("write JSON fixture: %v", err)
	}
}

func setMinimumPolicyEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{"CI_POLICY_CODE_COVERAGE", "CI_POLICY_DISABLE_VERSION_BUMPING", "CI_POLICY_INSTALL_FIREBASE_TOOLS", "CI_POLICY_GOLANGCI_LINT_CACHE", "CI_POLICY_RUN_GORELEASER", "CI_POLICY_CGO_ENABLED", "CI_POLICY_ALLOW_MAJOR_VERSION_BUMP", "CI_POLICY_ARTIFACT_ON_MAIN_ONLY", "CI_POLICY_EXACT_TREE_VALIDATION_REUSE", "CI_POLICY_REQUIRE_CONVENTIONAL_PR_TITLE"} {
		t.Setenv(name, "false")
	}
	for _, name := range []string{"CI_POLICY_GOLANGCI_LINT_CACHE_INVALIDATION_INTERVAL", "CI_POLICY_ARTIFACT_RETENTION_DAYS", "CI_POLICY_VALIDATION_RECEIPT_RETENTION_DAYS"} {
		t.Setenv(name, "7")
	}
}

// A merge commit's tree legitimately differs from the validated pull-request
// tree whenever main moved, which is the common case. A caller that protects
// main behind required pull-request checks may delegate validation to the
// green pull-request run instead of repeating it after the merge.
func TestResolveDelegatesMainValidationToTheGreenPullRequestRun(t *testing.T) {
	fixture := newResolveFixture(t)
	fixture.exactTreeReuse = false
	fixture.skipValidationOnMain = true
	fixture.artifacts = map[int64]map[string]any{}

	decision, err := resolveFixture(t, fixture)
	if err != nil {
		t.Fatal(err)
	}
	if !decision.Reuse || decision.ReceiptRunID != 123 {
		t.Fatalf("decision = %+v", decision)
	}
	if !strings.Contains(decision.Reason, "#9") {
		t.Fatalf("reason %q does not name the validated pull request", decision.Reason)
	}
}

func TestResolveFallsBackFromTreeDriftToDelegatedValidation(t *testing.T) {
	fixture := newResolveFixture(t)
	fixture.skipValidationOnMain = true
	fixture.receipt.Checkout.Tree = strings.Repeat("8", 40)
	fixture.rebuildArchive(t)

	decision, err := resolveFixture(t, fixture)
	if err != nil {
		t.Fatal(err)
	}
	if !decision.Reuse || !strings.Contains(decision.Reason, "validated green before merge") {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResolveRefusesDelegationWithoutExactlyOneGreenPullRequestRun(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*resolveFixtureData)
		want   string
	}{
		{name: "direct push to main", mutate: func(f *resolveFixtureData) { f.pulls = []map[string]any{} }, want: "pull request for landed SHA, found 0"},
		{name: "no green run for the head", mutate: func(f *resolveFixtureData) {
			f.runs["workflow_runs"] = []map[string]any{}
			f.runs["total_count"] = 0
		}, want: "validation run, found 0"},
		{name: "ambiguous green runs", mutate: addSecondReceiptCandidate, want: "validation run, found 2"},
		{name: "no reuse mode enabled", mutate: func(f *resolveFixtureData) { f.skipValidationOnMain = false }, want: "no validation reuse mode is enabled"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResolveFixture(t)
			fixture.exactTreeReuse = false
			fixture.skipValidationOnMain = true
			tc.mutate(fixture)
			decision, err := resolveFixture(t, fixture)
			if err != nil {
				t.Fatal(err)
			}
			if decision.Reuse {
				t.Fatalf("unproved boundary was reused: %+v", decision)
			}
			if !strings.Contains(decision.Reason, tc.want) {
				t.Fatalf("reason %q does not contain %q", decision.Reason, tc.want)
			}
		})
	}
}

// An absent or mis-plumbed CI_POLICY_VALIDATE_ON_MAIN must read as the safe
// workflow default, never as "skip validation".
func TestPolicyValidatesOnMainUnlessExplicitlyDisabled(t *testing.T) {
	setMinimumPolicyEnvironment(t)
	unset, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if !unset.ValidateOnMain {
		t.Fatal("unset validate_on_main must keep main validation enabled")
	}
	unsetDigest, err := PolicyDigest(unset)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("CI_POLICY_VALIDATE_ON_MAIN", "false")
	disabled, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if disabled.ValidateOnMain {
		t.Fatal("explicit false must disable main validation")
	}
	disabledDigest, err := PolicyDigest(disabled)
	if err != nil {
		t.Fatal(err)
	}
	if disabledDigest == unsetDigest {
		t.Fatal("changing the main-validation policy must change the policy digest")
	}
}

func TestPolicyDigestBindsConventionalPullRequestTitleRequirement(t *testing.T) {
	setMinimumPolicyEnvironment(t)
	disabled, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if disabled.RequireConventionalPullRequestTitle {
		t.Fatal("conventional pull request title validation must default to disabled")
	}
	disabledDigest, err := PolicyDigest(disabled)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("CI_POLICY_REQUIRE_CONVENTIONAL_PR_TITLE", "true")
	enabled, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if !enabled.RequireConventionalPullRequestTitle {
		t.Fatal("explicit true must require conventional pull request titles")
	}
	enabledDigest, err := PolicyDigest(enabled)
	if err != nil {
		t.Fatal(err)
	}
	if enabledDigest == disabledDigest {
		t.Fatal("changing the title-validation policy must change the policy digest")
	}
}

// The merge run starts the moment auto-merge fires -- when the required
// checks pass, and before the receipt job that follows them has published
// anything. Measured on sneat-co/sneat-go: receipt at 22:11:13, pull-request
// run concluded 22:11:18, this resolver asked at 22:11:21 and was told there
// were no successful runs. Evidence that is visibly still arriving must be
// waited for, or the optimization loses a race with itself on every merge.
func TestResolveWaitsForEvidenceStillArriving(t *testing.T) {
	restore := pollInterval
	pollInterval = time.Millisecond
	defer func() { pollInterval = restore }()

	fixture := newResolveFixture(t)
	ready := fixture.runs
	// First look: the run is still finishing and has published no receipt.
	running := cloneMap(ready["workflow_runs"].([]map[string]any)[0])
	running["status"] = "in_progress"
	running["conclusion"] = nil
	fixture.runs = map[string]any{"total_count": 1, "workflow_runs": []map[string]any{running}}
	pendingArtifacts := fixture.artifacts
	fixture.artifacts = map[int64]map[string]any{123: {"total_count": 0, "artifacts": []map[string]any{}}}

	looks := 0
	fixture.beforeRunsQuery = func() {
		if looks++; looks == 2 {
			fixture.runs, fixture.artifacts = ready, pendingArtifacts
		}
	}

	fixture.waitFor = time.Second
	decision, err := resolveFixture(t, fixture)
	if err != nil {
		t.Fatal(err)
	}
	if !decision.Reuse || decision.ReceiptRunID != 123 {
		t.Fatalf("a receipt that arrived moments later was not waited for: %+v", decision)
	}
	if looks < 2 {
		t.Fatalf("decided after %d look(s); it must re-check", looks)
	}
}

// Waiting is only ever justified by evidence in flight. A refusal that can
// never change must not spend the merge run's time.
func TestResolveDoesNotWaitOnASettledRefusal(t *testing.T) {
	restore := pollInterval
	pollInterval = time.Hour // any wait at all would hang the test
	defer func() { pollInterval = restore }()

	for _, tc := range []struct {
		name   string
		mutate func(*resolveFixtureData)
	}{
		{name: "direct push to main", mutate: func(f *resolveFixtureData) { f.pulls = []map[string]any{} }},
		{name: "the run failed", mutate: func(f *resolveFixtureData) {
			run := f.runs["workflow_runs"].([]map[string]any)[0]
			run["status"], run["conclusion"] = "completed", "failure"
		}},
		{name: "landed tree mismatch", mutate: func(f *resolveFixtureData) {
			f.receipt.Checkout.Tree = strings.Repeat("8", 40)
			f.rebuildArchive(t)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResolveFixture(t)
			tc.mutate(fixture)
			fixture.waitFor = time.Hour
			decision, err := resolveFixture(t, fixture)
			if err != nil {
				t.Fatal(err)
			}
			if decision.Reuse || decision.Pending {
				t.Fatalf("decision = %+v", decision)
			}
		})
	}
}

func TestSecondaryInstallationIsBoundToPolicyReceipt(t *testing.T) {
	setMinimumPolicyEnvironment(t)
	first, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	original, err := PolicyDigest(first)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CI_POLICY_GOPRIVATE_GITHUB_APP_SECONDARY_OWNER", "datatug")
	t.Setenv("CI_POLICY_GOPRIVATE_GITHUB_APP_SECONDARY_REPOSITORIES", "datatug-core")
	second, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if second.GoPrivateGitHubAppSecondaryOwner != "datatug" || second.GoPrivateGitHubAppSecondaryRepositories != "datatug-core" {
		t.Fatal("secondary policy inputs ignored")
	}
	changed, err := PolicyDigest(second)
	if err != nil {
		t.Fatal(err)
	}
	if changed == original {
		t.Fatal("secondary installation did not change policy digest")
	}
}

func TestExactRepositoryRecipientsBindPolicyWithoutChangingLegacyJSON(t *testing.T) {
	setMinimumPolicyEnvironment(t)
	t.Setenv("CI_POLICY_GOPRIVATE_GIT_REPOSITORIES", "")
	original, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	oldJSON, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(oldJSON), "goprivate_git_repositories") {
		t.Fatal("empty additive input changed legacy policy serialization")
	}
	first, err := PolicyDigest(original)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CI_POLICY_GOPRIVATE_GIT_REPOSITORIES", "github.com/another-org/private-module")
	changed, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	second, err := PolicyDigest(changed)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("exact repository credential policy was omitted from validation binding")
	}
	encoded, err := json.Marshal(changed)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"goprivate_git_repositories":"github.com/another-org/private-module"`) {
		t.Fatal("exact recipient policy was not serialized")
	}
}

func TestPolicyDigestBindsCoverageCommand(t *testing.T) {
	setMinimumPolicyEnvironment(t)
	t.Setenv("CI_POLICY_COVERAGE_COMMAND", "")
	baseline, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.CoverageCommand != "" || bytes.Contains(encoded, []byte(`"coverage_command"`)) {
		t.Fatal("empty coverage command must preserve legacy policy JSON")
	}
	previous, err := PolicyDigest(baseline)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"bash scripts/coverage.sh", "bash scripts/coverage.sh\nprintf 'done\\n'", ""} {
		t.Setenv("CI_POLICY_COVERAGE_COMMAND", command)
		policy, err := PolicyFromEnvironment()
		if err != nil {
			t.Fatal(err)
		}
		if policy.CoverageCommand != command {
			t.Fatalf("command=%q, want=%q", policy.CoverageCommand, command)
		}
		digest, err := PolicyDigest(policy)
		if err != nil {
			t.Fatal(err)
		}
		if digest == previous {
			t.Fatal("changing coverage command must change policy digest")
		}
		previous = digest
	}
}

// The import rules a run checked are part of its policy: a receipt from a
// run with other rules is not reused, and empty rules keep the legacy JSON.
func TestPolicyDigestBindsImportRules(t *testing.T) {
	setMinimumPolicyEnvironment(t)
	t.Setenv("CI_POLICY_FORBIDDEN_IMPORTS", "")
	t.Setenv("CI_POLICY_ALLOWED_IMPORTS", "")
	baseline, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(baseline)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte(`"forbidden_imports"`)) || bytes.Contains(encoded, []byte(`"allowed_imports"`)) {
		t.Fatal("empty import rules must preserve legacy policy JSON")
	}
	seen := map[string]string{}
	digest := func() string {
		t.Helper()
		policy, err := PolicyFromEnvironment()
		if err != nil {
			t.Fatal(err)
		}
		d, err := PolicyDigest(policy)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, tc := range []struct{ forbidden, allowed string }{
		{"", ""},
		{"github.com/dal-go/dalgo/adapters/dalgo2memory", ""},
		{"github.com/dal-go/dalgo/adapters/dalgo2memory", "example.com/core github.com/dal-go/dalgo/adapters/dalgo2memory"},
	} {
		t.Setenv("CI_POLICY_FORBIDDEN_IMPORTS", tc.forbidden)
		t.Setenv("CI_POLICY_ALLOWED_IMPORTS", tc.allowed)
		d := digest()
		key := tc.forbidden + "|" + tc.allowed
		for other, otherDigest := range seen {
			if otherDigest == d {
				t.Fatalf("rules %q and %q share digest %s", key, other, d)
			}
		}
		seen[key] = d
	}
}

func TestPolicyDigestBindsNormalizedRunnerSelection(t *testing.T) {
	setMinimumPolicyEnvironment(t)
	digest := func(runsOn string) string {
		t.Helper()
		t.Setenv("CI_POLICY_RUNS_ON", runsOn)
		policy, err := PolicyFromEnvironment()
		if err != nil {
			t.Fatal(err)
		}
		value, err := PolicyDigest(policy)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	hosted := digest(`"ubuntu-latest"`)
	if unset := digest(""); unset != hosted {
		t.Fatal("an unset runner selection must equal the GitHub-hosted default")
	}
	selfHosted := digest(`["self-hosted", "sneat-vm"]`)
	if selfHosted == hosted {
		t.Fatal("a runner change must change the policy digest")
	}
	if spaced := digest(`[ "self-hosted","sneat-vm" ]`); spaced != selfHosted {
		t.Fatal("equivalent runner JSON must normalize to one digest")
	}
}

func TestRunnerChangeForcesRevalidation(t *testing.T) {
	setMinimumPolicyEnvironment(t)
	t.Setenv("CI_POLICY_RUNS_ON", `"ubuntu-latest"`)
	validated, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	validatedDigest, err := PolicyDigest(validated)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CI_POLICY_RUNS_ON", `["self-hosted","linux","arm64"]`)
	current, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	currentDigest, err := PolicyDigest(current)
	if err != nil {
		t.Fatal(err)
	}

	fixture := newResolveFixture(t)
	fixture.receipt.Policy.Digest = validatedDigest
	fixture.rebuildArchive(t)
	decision, err := resolveFixtureWithPolicy(t, fixture, currentDigest)
	if err != nil {
		t.Fatal(err)
	}
	if decision.Reuse {
		t.Fatalf("a receipt validated on another runner was reused: %+v", decision)
	}
}

func TestPolicyRejectsInvalidRunnerSelection(t *testing.T) {
	setMinimumPolicyEnvironment(t)
	t.Setenv("CI_POLICY_RUNS_ON", `[self-hosted`)
	if _, err := PolicyFromEnvironment(); err == nil {
		t.Fatal("invalid runner JSON must be rejected")
	}
}

// A receipt made without the hostile test environment must not satisfy a run
// that asks for it.
func TestPolicyDigestBindsTheHostileTestEnvironment(t *testing.T) {
	digest := func(value string) string {
		t.Setenv("CI_POLICY_HOSTILE_TEST_ENVIRONMENT", value)
		policy, err := PolicyFromEnvironment()
		if err != nil {
			t.Fatal(err)
		}
		digest, err := PolicyDigest(policy)
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	if on := digest("true"); on == digest("false") || on != digest("") {
		t.Fatal("the policy digest must change with the setting, and unset must mean on")
	}
}
