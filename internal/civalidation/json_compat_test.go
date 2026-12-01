package civalidation

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestJSONCompatibilityPolicyCanonicalDigest(t *testing.T) {
	var populated Policy
	value := reflect.ValueOf(&populated).Elem()
	for i := 0; i < value.NumField(); i++ {
		switch value.Field(i).Kind() {
		case reflect.String:
			value.Field(i).SetString("<>&\u2028\u2029雪\xff/" + value.Type().Field(i).Name)
		case reflect.Bool:
			value.Field(i).SetBool(true)
		case reflect.Int:
			value.Field(i).SetInt(1)
		}
	}
	for _, policy := range []Policy{{}, populated, {RunsOn: `{"z":1e2,"a":"\u003c"}`, AllowedImports: "", ForbiddenImports: "<>&"}} {
		canonical, err := json.Marshal(policy)
		if err != nil {
			t.Fatal(err)
		}
		hash := sha256.Sum256(canonical)
		want := "sha256:" + hex.EncodeToString(hash[:])
		if got, err := PolicyDigest(policy); err != nil || got != want {
			t.Fatalf("digest=%s/%v want=%s canonical=%q", got, err, want, canonical)
		}
	}
}

func TestJSONCompatibilityRunnerLexemesAndErrors(t *testing.T) {
	inputs := []string{"", " \t\n", `"ubuntu-latest"`, ` ["self-hosted", "linux"] `,
		`{"z":1e2,"a":-0,"z":1.00,"group":"<>&\u2028\ud800"}`, "{\"x\":\"\xff\u2028\u2029\"}",
		`null`, `false`, `9007199254740993`, `1e999`, `{} {}`, `{"x": }`, `{"x":`, `[1,]`, `01`, `1e`, `1e+`, `-`, `[1e`, `{"x":1e`, `"\q"`, "[\v1]", "\u00a0{}\u00a0"}
	complete := `{"group":"runner\u003c","labels":["self-hosted",1e+2,true,null]}`
	for i := 0; i < len(complete); i++ {
		inputs = append(inputs, complete[:i])
	}
	for _, input := range inputs {
		raw := strings.TrimSpace(input)
		want := defaultRunsOn
		var wantErr error
		if raw != "" {
			var compact bytes.Buffer
			wantErr = json.Compact(&compact, []byte(raw))
			if wantErr != nil {
				want, wantErr = "", fmt.Errorf("CI_POLICY_RUNS_ON must be JSON: %w", wantErr)
			} else {
				want = compact.String()
			}
		}
		got, gotErr := normalizeRunsOn(input)
		if got != want || !reflect.DeepEqual(gotErr, wantErr) {
			t.Fatalf("input=%q got=%q/%#v want=%q/%#v", input, got, gotErr, want, wantErr)
		}
	}
}

func compatibilityReceiptArchive(t *testing.T, data string) []byte {
	t.Helper()
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	f, err := w.Create(ReceiptFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(f, data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestJSONCompatibilityReceiptFirstValueStrictness(t *testing.T) {
	sources := []string{"", " \n", `null`, `{}`, `{} {} junk`, `{"SCHEMA":1,"schema":2,"required_jobs":{"go_lint":"failure","go_lint":"success"}} trailing`,
		`{"repository":"\ud800"}`, "{\"repository\":\"\xff\"}", `{"unknown":true}`, `{"workflow":{"unknown":true}}`,
		`{"schema":"bad"}`, `{"workflow":{"run_id":9007199254740993}}`, `{"workflow":{"run_id":9223372036854775808}}`,
		`{"required_jobs":null}`, `{"schema":1,}`, `[1]`}
	sources = append(sources, " \n{\"schema\":\"bad\"}", " \n{\"schema\": }", `{"unknown":true,}`, `{} {"schema":"bad"}`,
		`{"unknown":true,"schema":"bad"}`, `{"schema":"bad","unknown":true}`, `{"schema":"bad","schema":1}`, `{"workflow":{"run_\u0069d":77,"RUN_ID":88}}`, `{}junk`)
	complete := `{"schema":1,"workflow":{"run_id":123}}`
	for i := 0; i < len(complete); i++ {
		sources = append(sources, complete[:i])
	}
	for _, raw := range sources {
		var want Receipt
		old := json.NewDecoder(strings.NewReader(raw))
		old.DisallowUnknownFields()
		wantErr := old.Decode(&want)
		if wantErr != nil {
			want, wantErr = Receipt{}, fmt.Errorf("decode receipt: %w", wantErr)
		}
		got, gotErr := receiptFromArchive(compatibilityReceiptArchive(t, raw))
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotErr, wantErr) {
			t.Fatalf("input=%q got=%#v/%#v want=%#v/%#v", raw, got, gotErr, want, wantErr)
		}
	}
}

func TestJSONCompatibilityAPIValuesAndErrors(t *testing.T) {
	for _, raw := range []string{"", `null`, `{}`, `{"NAME":"old","name":"new","n":9007199254740993}`, `{"n":1.5}`, `{"n":9223372036854775808}`, `{"name":"\ud800"}`, "{\"name\":\"\xff\"}", `{} {}`, `{"n": }`} {
		var want, got struct {
			Name string
			N    int64
		}
		wantErr := json.Unmarshal([]byte(raw), &want)
		if wantErr != nil {
			wantErr = fmt.Errorf("decode JSON: %w", wantErr)
		}
		r := resolver{cfg: ResolveConfig{APIURL: "https://fixture.invalid", Token: "fixture"}, client: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(raw))}, nil
		})}}
		gotErr := r.getJSON(context.Background(), "/fixture", &got)
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotErr, wantErr) {
			t.Fatalf("input=%q got=%#v/%#v want=%#v/%#v", raw, got, gotErr, want, wantErr)
		}
	}
}
