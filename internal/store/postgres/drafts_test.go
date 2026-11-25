package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/sagart-cactus/sprintfoundry/internal/store/postgres"
)

// A draft is read back as it was stored, by its digest. Storing the same
// digest again replaces the row with the newest draft, so no field of an
// earlier one, such as its branch, is kept beside the newest.
func TestDraftRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := open(t, freshURL(t))
	criteria, err := s.PutInput(ctx, "criteria", []byte("# Export\n\nAs an owner I can export.\n"))
	if err != nil {
		t.Fatal(err)
	}
	suite, err := s.PutInput(ctx, "check-suite", []byte("version: 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := s.PutInput(ctx, "run-spec", []byte("version: 1\n# spec\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := postgres.Draft{
		Digest: "sha256:d1", Repository: "github.com/o/r", Source: postgres.SourceLinear, IssueRef: "ENG-7", IssueUID: "lin-uid-7",
		IssueDigest: "sha256:i1", Base: "0123456789abcdef0123456789abcdef01234567", BaseBranch: "main",
		CriteriaDigest: criteria, SuiteDigest: suite, RunSpecDigest: spec,
		Interface: "The export is served at `GET /invoices/export.csv`.", Rationale: "I looked at /invoices.",
		BuilderSkills: "sha256:b1", ReviewerSkills: "",
		Baseline: json.RawMessage(`[{"ID":"export-owner","Want":"fails","Got":"failed"}]`),
	}
	if err := s.PutDraft(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetDraft(ctx, want.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if got.CreatedAt.IsZero() {
		t.Error("no creation time")
	}
	var gotBaseline, wantBaseline any
	_ = json.Unmarshal(got.Baseline, &gotBaseline)
	_ = json.Unmarshal(want.Baseline, &wantBaseline)
	if b, _ := json.Marshal(gotBaseline); string(b) != mustJSON(t, wantBaseline) {
		t.Errorf("baseline %s, want %s", got.Baseline, want.Baseline)
	}
	plain := want
	got.CreatedAt, got.Baseline, plain.Baseline = plain.CreatedAt, nil, nil
	if !reflect.DeepEqual(got, plain) {
		t.Errorf("read back\n%+v\nwant\n%+v", got, want)
	}

	again := want
	again.Rationale, again.Baseline = "A second look.", json.RawMessage(`[]`)
	again.IssueRef, again.BaseBranch = "OPS-7", "release"
	if err := s.PutDraft(ctx, again); err != nil {
		t.Fatal(err)
	}
	got, err = s.GetDraft(ctx, want.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Baseline) != "[]" {
		t.Errorf("stored again: baseline %s", got.Baseline)
	}
	got.CreatedAt, got.Baseline, again.Baseline = again.CreatedAt, nil, nil
	if !reflect.DeepEqual(got, again) {
		t.Errorf("stored again\n%+v\nwant\n%+v", got, again)
	}

	if _, err := s.GetDraft(ctx, "sha256:none"); !errors.Is(err, postgres.ErrNotFound) {
		t.Errorf("missing draft: %v", err)
	}
	// A draft names stored inputs.
	bad := want
	bad.Digest, bad.SuiteDigest = "sha256:d2", "sha256:not-stored"
	if err := s.PutDraft(ctx, bad); err == nil {
		t.Error("a draft naming a suite that is not stored was accepted")
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
