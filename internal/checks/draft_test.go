package checks

import (
	"errors"
	"strings"
	"testing"
)

const plainSuite = `version: 1
actors: [owner]
checks:
  - id: export-owner
    criterion: export-csv
    http:
      as: owner
      request: GET /invoices/export.csv
      expect:
        status: 200
  - id: page-still-works
    criterion: export-csv
    http:
      as: owner
      request: GET /invoices
      expect:
        status: 200
`

const draftSuite = `version: 1
actors: [owner]
checks:
  - id: export-owner
    criterion: export-csv
    baseline: fails
    http:
      as: owner
      request: GET /invoices/export.csv
      expect:
        status: 200
  - id: page-still-works
    criterion: export-csv
    http:
      as: owner
      request: GET /invoices
      expect:
        status: 200
    baseline: "passes"
`

func TestParseDraftStripsBaseline(t *testing.T) {
	want, err := Parse([]byte(plainSuite))
	if err != nil {
		t.Fatal(err)
	}
	got, baselines, err := ParseDraft([]byte(draftSuite))
	if err != nil {
		t.Fatalf("ParseDraft: %v", err)
	}
	if got.Digest() != want.Digest() {
		t.Errorf("digest %s, want %s", got.Digest(), want.Digest())
	}
	if len(baselines) != 2 || baselines["export-owner"] != BaselineFails || baselines["page-still-works"] != BaselinePasses {
		t.Errorf("baselines = %v", baselines)
	}

	_, none, err := ParseDraft([]byte(plainSuite))
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("no baseline: map = %v, err = %v", none, err)
	}
	// Parse itself still refuses the field.
	if _, err := Parse([]byte(draftSuite)); !errors.Is(err, ErrInvalidSuite) {
		t.Errorf("Parse accepted baseline: %v", err)
	}
}

func TestParseDraftRefusesAnUnknownBaseline(t *testing.T) {
	for name, mutate := range map[string]func(string) string{
		"unknown value": func(s string) string { return strings.Replace(s, "baseline: fails", "baseline: maybe", 1) },
		"not a string":  func(s string) string { return strings.Replace(s, "baseline: fails", "baseline: [fails]", 1) },
		"twice": func(s string) string {
			return strings.Replace(s, "baseline: fails", "baseline: fails\n    baseline: fails", 1)
		},
		"on the suite": func(s string) string { return strings.Replace(s, "version: 1", "version: 1\nbaseline: fails", 1) },
		"inside http": func(s string) string {
			return strings.Replace(s, "      expect:\n", "      baseline: fails\n      expect:\n", 1)
		},
		"second document": func(s string) string { return s + "---\nversion: 1\n" },
		"unknown field": func(s string) string {
			return strings.Replace(s, "baseline: fails", "baseline: fails\n    basline: x", 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := ParseDraft([]byte(mutate(draftSuite)))
			if !errors.Is(err, ErrInvalidSuite) {
				t.Errorf("err = %v, want ErrInvalidSuite", err)
			}
		})
	}
}

func TestCompareBaselineFlags(t *testing.T) {
	cases := []struct {
		want Baseline
		got  Outcome
		flag string
	}{
		{BaselineFails, Failed, ""},
		{BaselineFails, Passed, "passes on the unchanged application"},
		{BaselineFails, Inconclusive, "inconclusive on the unchanged application"},
		{BaselinePasses, Passed, ""},
		{BaselinePasses, Failed, "fails on the unchanged application"},
		{BaselinePasses, Inconclusive, "inconclusive on the unchanged application"},
	}
	for _, c := range cases {
		r := Report{Checks: []CheckGrade{{ID: "a", Criterion: "x", Outcome: c.got}}}
		out := CompareBaseline(r, map[string]Baseline{"a": c.want})
		if len(out) != 1 || out[0].Flag != c.flag || out[0].Want != c.want || out[0].Got != c.got {
			t.Errorf("want %s got %s: %+v, flag want %q", c.want, c.got, out, c.flag)
		}
	}

	t.Run("suite order, every check", func(t *testing.T) {
		r := Report{Checks: []CheckGrade{
			{ID: "b", Criterion: "y", Outcome: Passed},
			{ID: "none", Criterion: "z", Outcome: Passed},
			{ID: "a", Criterion: "x", Outcome: Failed},
		}}
		out := CompareBaseline(r, map[string]Baseline{"a": BaselineFails, "b": BaselinePasses, "gone": BaselineFails})
		if len(out) != 3 || out[0].ID != "b" || out[1].ID != "none" || out[2].ID != "a" || out[0].Criterion != "y" {
			t.Fatalf("out = %+v", out)
		}
		if n := out[1]; n.Want != "" || n.Got != Passed || n.Flag != "no baseline expectation" {
			t.Errorf("unmarked check = %+v", n)
		}
		if out[0].Flag != "" || out[2].Flag != "" {
			t.Errorf("marked checks flagged: %+v", out)
		}
	})
}
