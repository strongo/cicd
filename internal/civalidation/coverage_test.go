package civalidation

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type failingBody struct{ readErr, closeErr error }

func (b failingBody) Read([]byte) (int, error) {
	if b.readErr != nil {
		return 0, b.readErr
	}
	return 0, io.EOF
}
func (b failingBody) Close() error { return b.closeErr }

func respond(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

// scenario answers the resolver's GitHub API calls. A route whose key is a
// substring of the request path replaces the happy-path answer.
type scenario struct {
	routes  map[string]func() (*http.Response, error)
	archive []byte
	digest  string
}

const (
	pullJSON     = `[{"number":9,"merged_at":"2026-09-06T00:00:00Z","merge_commit_sha":"` + testLandedSHA + `","base":{"ref":"main"},"head":{"ref":"feature","sha":"` + testHeadSHA + `","repo":{"full_name":"` + testRepository + `"}}}]`
	runsJSON     = `{"total_count":1,"workflow_runs":[{"id":123,"workflow_id":77,"run_attempt":1,"event":"pull_request","status":"completed","conclusion":"success","head_branch":"feature","head_sha":"` + testHeadSHA + `","head_repository":{"full_name":"` + testRepository + `"}}]}`
	runningJSON  = `{"total_count":1,"workflow_runs":[{"id":123,"workflow_id":77,"event":"pull_request","status":"in_progress","head_branch":"feature","head_sha":"` + testHeadSHA + `","head_repository":{"full_name":"` + testRepository + `"}}]}`
	currentRunOK = `{"id":456,"workflow_id":77}`
	validReceipt = `{"schema":1}`
)

func (s *scenario) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		path := r.URL.RequestURI()
		for key, handler := range s.routes {
			if strings.Contains(path, key) {
				return handler()
			}
		}
		switch {
		case strings.Contains(path, "/pulls"):
			return respond(200, pullJSON), nil
		case strings.Contains(path, "/workflows/"):
			return respond(200, runsJSON), nil
		case strings.Contains(path, "/artifacts?"):
			return respond(200, `{"total_count":1,"artifacts":[{"id":321,"name":"`+ReceiptName+`","digest":"`+s.digest+`"}]}`), nil
		case strings.Contains(path, "/zip"):
			return respond(200, string(s.archive)), nil
		default:
			return respond(200, currentRunOK), nil
		}
	})}
}

func zipOf(t *testing.T, name, content string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	file, err := writer.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func sha(archive []byte) string {
	digest := sha256.Sum256(archive)
	return "sha256:" + hex.EncodeToString(digest[:])
}

func newScenario(t *testing.T, archive []byte) *scenario {
	t.Helper()
	return &scenario{routes: map[string]func() (*http.Response, error){}, archive: archive, digest: sha(archive)}
}

func (s *scenario) resolve(t *testing.T) (Decision, error) {
	t.Helper()
	return Resolve(context.Background(), s.client(), ResolveConfig{APIURL: "https://api.example", Token: "token", Repository: testRepository, LandedSHA: testLandedSHA, LandedTree: testLandedTree, TargetBranch: "main", CurrentRunID: 456, WorkflowRevision: testWorkflowSHA, PolicyDigest: testPolicyDigest, ExactTreeReuse: true})
}

func status(code int) func() (*http.Response, error) {
	return func() (*http.Response, error) { return respond(code, "{}"), nil }
}

func body(text string) func() (*http.Response, error) {
	return func() (*http.Response, error) { return respond(200, text), nil }
}

func TestResolveFailsClosedOnEveryAPIFailure(t *testing.T) {
	good := zipOf(t, ReceiptFile, validReceipt)
	errorCases := map[string]map[string]func() (*http.Response, error){
		"pull request list": {"/pulls": status(500)},
		"current run":       {"/actions/runs/456": status(500)},
		"workflow run list": {"/workflows/": status(500)},
		"artifact list":     {"/artifacts?": status(500)},
		"receipt download":  {"/zip": status(500)},
		"malformed JSON":    {"/pulls": body("{")},
		"transport":         {"/pulls": func() (*http.Response, error) { return nil, errors.New("dial") }},
		"unreadable body": {"/pulls": func() (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: failingBody{readErr: errors.New("read")}}, nil
		}},
		"unclosable body": {"/pulls": func() (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: failingBody{closeErr: errors.New("close")}}, nil
		}},
	}
	for name, routes := range errorCases {
		t.Run(name, func(t *testing.T) {
			s := newScenario(t, good)
			s.routes = routes
			if _, err := s.resolve(t); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestResolveRefusesAmbiguousOrUnverifiableEvidence(t *testing.T) {
	good := zipOf(t, ReceiptFile, validReceipt)
	cases := map[string]struct {
		routes  map[string]func() (*http.Response, error)
		archive []byte
		digest  string
	}{
		"current run without workflow ID": {routes: map[string]func() (*http.Response, error){"/actions/runs/456": body(`{"id":456}`)}},
		"paginated runs":                  {routes: map[string]func() (*http.Response, error){"/workflows/": body(`{"total_count":2,"workflow_runs":[]}`)}},
		"paginated artifacts":             {routes: map[string]func() (*http.Response, error){"/artifacts?": body(`{"total_count":2,"artifacts":[]}`)}},
		"missing digest":                  {digest: "none"},
		"not a zip":                       {archive: []byte("plain")},
		"wrong entry name":                {archive: zipOf(t, "other.json", validReceipt)},
		"invalid receipt JSON":            {archive: zipOf(t, ReceiptFile, "{")},
		"unknown receipt field":           {archive: zipOf(t, ReceiptFile, `{"unknown":1}`)},
		"unsupported schema":              {archive: zipOf(t, ReceiptFile, `{"schema":2}`)},
		"invalid checkout SHA":            {archive: zipOf(t, ReceiptFile, `{"schema":1,"repository":"`+testRepository+`","pull_request":{"number":9,"head_ref":"feature","head_sha":"`+testHeadSHA+`"},"checkout":{"sha":"zz","tree":"`+testLandedTree+`"},"workflow":{"revision":"`+testWorkflowSHA+`","run_id":123,"run_attempt":0,"workflow_id":77}}`)},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			archive := c.archive
			if archive == nil {
				archive = good
			}
			s := newScenario(t, archive)
			s.routes = c.routes
			if c.digest != "" {
				s.digest = c.digest
			}
			decision, err := s.resolve(t)
			if err != nil {
				t.Fatal(err)
			}
			if decision.Reuse {
				t.Fatalf("evidence must not be accepted: %+v", decision)
			}
		})
	}
}

func TestReceiptFromArchiveRejectsUnreadableEntry(t *testing.T) {
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	file, err := writer.CreateRaw(&zip.FileHeader{Name: ReceiptFile, Method: 99, UncompressedSize64: 4, CompressedSize64: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := receiptFromArchive(buffer.Bytes()); err == nil {
		t.Fatal("an entry with an unsupported compression method must be rejected")
	}
}

func TestResolveStopsWaitingWhenContextEnds(t *testing.T) {
	s := newScenario(t, nil)
	s.routes["/workflows/"] = body(runningJSON)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	decision, err := Resolve(ctx, s.client(), ResolveConfig{APIURL: "https://api.example", Token: "token", Repository: testRepository, LandedSHA: testLandedSHA, LandedTree: testLandedTree, TargetBranch: "main", CurrentRunID: 456, WorkflowRevision: testWorkflowSHA, PolicyDigest: testPolicyDigest, ExactTreeReuse: true, WaitFor: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if decision.Reuse || !decision.Pending {
		t.Fatalf("decision = %+v", decision)
	}
}

func TestResolveRejectsIncompleteConfigurationAndBadURL(t *testing.T) {
	if _, err := Resolve(context.Background(), nil, ResolveConfig{}); err == nil {
		t.Fatal("incomplete configuration must be rejected")
	}
	s := newScenario(t, nil)
	_, err := Resolve(context.Background(), s.client(), ResolveConfig{APIURL: "http://\x7f", Token: "token", Repository: testRepository, LandedSHA: testLandedSHA, LandedTree: testLandedTree, TargetBranch: "main", CurrentRunID: 456, WorkflowRevision: testWorkflowSHA, PolicyDigest: testPolicyDigest, ExactTreeReuse: true})
	if err == nil {
		t.Fatal("an invalid API URL must be rejected")
	}
}

func TestLookupWorkflowID(t *testing.T) {
	s := newScenario(t, nil)
	id, err := LookupWorkflowID(context.Background(), s.client(), "https://api.example", "token", testRepository, 456)
	if err != nil || id != 77 {
		t.Fatalf("id = %d, err = %v", id, err)
	}

	s.routes["/actions/runs/"] = body(`{"id":456}`)
	if _, err := LookupWorkflowID(context.Background(), s.client(), "https://api.example", "token", testRepository, 456); err == nil {
		t.Fatal("a run without a workflow ID must be rejected")
	}
	s.routes["/actions/runs/"] = status(500)
	if _, err := LookupWorkflowID(context.Background(), s.client(), "https://api.example", "token", testRepository, 456); err == nil {
		t.Fatal("an API failure must be reported")
	}

	// Default client and default API host, answered by a stubbed transport.
	previous := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = previous })
	http.DefaultClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.github.com" {
			t.Errorf("host = %s", r.URL.Host)
		}
		return respond(200, currentRunOK), nil
	})}
	if id, err := LookupWorkflowID(context.Background(), nil, "", "token", testRepository, 456); err != nil || id != 77 {
		t.Fatalf("id = %d, err = %v", id, err)
	}
}

func TestParseInt64RejectsNonPositive(t *testing.T) {
	for _, value := range []string{"0", "-1", "x"} {
		if _, err := ParseInt64("n", value); err == nil {
			t.Errorf("%q must be rejected", value)
		}
	}
}

func TestPolicyFromEnvironmentRejectsEveryMalformedInput(t *testing.T) {
	booleans := []string{"CODE_COVERAGE", "DISABLE_VERSION_BUMPING", "INSTALL_FIREBASE_TOOLS", "GOLANGCI_LINT_CACHE", "RUN_GORELEASER", "CGO_ENABLED", "ALLOW_MAJOR_VERSION_BUMP", "ARTIFACT_ON_MAIN_ONLY", "EXACT_TREE_VALIDATION_REUSE", "VALIDATE_ON_MAIN", "REQUIRE_CONVENTIONAL_PR_TITLE"}
	numbers := []string{"GOLANGCI_LINT_CACHE_INVALIDATION_INTERVAL", "MIN_TEST_COVERAGE_PERCENT", "ARTIFACT_RETENTION_DAYS", "VALIDATION_RECEIPT_RETENTION_DAYS"}
	for _, name := range append(append([]string{}, booleans...), numbers...) {
		t.Run(name, func(t *testing.T) {
			setMinimumPolicyEnvironment(t)
			t.Setenv("CI_POLICY_"+name, "not-valid")
			if _, err := PolicyFromEnvironment(); err == nil {
				t.Fatal("malformed input must be rejected")
			}
		})
	}
}

func TestPolicyFromEnvironmentTreatsUnsetBooleansAsFalse(t *testing.T) {
	for _, name := range []string{"CODE_COVERAGE", "DISABLE_VERSION_BUMPING", "INSTALL_FIREBASE_TOOLS", "GOLANGCI_LINT_CACHE", "RUN_GORELEASER", "CGO_ENABLED", "ALLOW_MAJOR_VERSION_BUMP", "ARTIFACT_ON_MAIN_ONLY", "EXACT_TREE_VALIDATION_REUSE", "VALIDATE_ON_MAIN", "REQUIRE_CONVENTIONAL_PR_TITLE", "RUNS_ON", "GOLANGCI_LINT_CACHE_INVALIDATION_INTERVAL", "MIN_TEST_COVERAGE_PERCENT", "ARTIFACT_RETENTION_DAYS", "VALIDATION_RECEIPT_RETENTION_DAYS"} {
		t.Setenv("CI_POLICY_"+name, "")
	}
	policy, err := PolicyFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if policy.CodeCoverage || !policy.ValidateOnMain || policy.RunsOn != defaultRunsOn {
		t.Fatalf("policy = %+v", policy)
	}
}

func TestValidObjectID(t *testing.T) {
	for value, want := range map[string]bool{strings.Repeat("a", 40): true, strings.Repeat("a", 39): false, strings.Repeat("a", 65): false, strings.Repeat("z", 40): false} {
		if got := validObjectID(value); got != want {
			t.Errorf("validObjectID(%q) = %v", value, got)
		}
	}
}
