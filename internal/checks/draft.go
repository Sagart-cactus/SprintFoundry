package checks

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"go.yaml.in/yaml/v3"
)

// Baseline is what a person drafting a check expects it to do against the
// unchanged application. It is draft metadata: it is never part of a frozen
// suite and never changes the digest.
type Baseline string

const (
	// BaselineFails marks a check for behavior that does not exist yet.
	BaselineFails Baseline = "fails"
	// BaselinePasses marks a check that guards behavior that already works.
	BaselinePasses Baseline = "passes"
)

// ParseDraft reads a draft suite. It accepts a baseline field on a check and
// nothing else new, and keeps every protection of Parse. The suite it returns
// has the field stripped, so its digest is the digest of the same YAML
// written without it. The map holds the baseline of each check that has one.
func ParseDraft(data []byte) (Suite, map[string]Baseline, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return Suite{}, nil, fmt.Errorf("%w: %v", ErrInvalidSuite, err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return Suite{}, nil, fmt.Errorf("%w: the file holds more than one YAML document", ErrInvalidSuite)
	}
	baselines, err := stripBaselines(&doc)
	if err != nil {
		return Suite{}, nil, fmt.Errorf("%w: %v", ErrInvalidSuite, err)
	}
	stripped, err := yaml.Marshal(&doc)
	if err != nil {
		return Suite{}, nil, fmt.Errorf("%w: %v", ErrInvalidSuite, err)
	}
	s, err := Parse(stripped)
	if err != nil {
		return Suite{}, nil, err
	}
	return s, baselines, nil
}

// stripBaselines removes the baseline key from each check mapping and returns
// the values by check ID. A baseline anywhere else is left in place, where
// Parse refuses it as an unknown field.
func stripBaselines(doc *yaml.Node) (map[string]Baseline, error) {
	out := map[string]Baseline{}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return out, nil // Parse reports the real problem
	}
	root := doc.Content[0]
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "checks" || root.Content[i+1].Kind != yaml.SequenceNode {
			continue
		}
		for _, check := range root.Content[i+1].Content {
			if err := stripCheck(check, out); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func stripCheck(check *yaml.Node, out map[string]Baseline) error {
	if check.Kind != yaml.MappingNode {
		return nil
	}
	var id string
	var value *yaml.Node
	kept := check.Content[:0:0]
	for i := 0; i+1 < len(check.Content); i += 2 {
		k, v := check.Content[i], check.Content[i+1]
		switch k.Value {
		case "id":
			if v.Kind == yaml.ScalarNode {
				id = v.Value
			}
		case "baseline":
			if value != nil {
				return errors.New("a check has baseline twice")
			}
			value = v
			continue
		}
		kept = append(kept, k, v)
	}
	if value == nil {
		return nil
	}
	if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
		return errors.New("baseline must be fails or passes")
	}
	b := Baseline(value.Value)
	if b != BaselineFails && b != BaselinePasses {
		return fmt.Errorf("baseline %q must be fails or passes", value.Value)
	}
	if id == "" {
		return errors.New("a check with a baseline needs an id")
	}
	out[id] = b
	check.Content = kept
	return nil
}

// BaselineResult compares what a drafter expected of one check on the
// unchanged application with what the check did.
type BaselineResult struct {
	ID        string
	Criterion string
	Want      Baseline
	Got       Outcome
	// Flag is empty when Want and Got agree.
	Flag string
}

// CompareBaseline lists every check of r in suite order, so a person sees
// them all. A check without a baseline has an empty Want and the flag "no
// baseline expectation". Otherwise the flag is set where the check behaved
// unexpectedly, and an inconclusive check is always flagged.
func CompareBaseline(r Report, want map[string]Baseline) []BaselineResult {
	var out []BaselineResult
	for _, g := range r.Checks {
		w, ok := want[g.ID]
		res := BaselineResult{ID: g.ID, Criterion: g.Criterion, Want: w, Got: g.Outcome}
		switch {
		case !ok:
			res.Flag = "no baseline expectation"
		case g.Outcome == Inconclusive:
			res.Flag = "inconclusive on the unchanged application"
		case w == BaselineFails && g.Outcome == Passed:
			res.Flag = "passes on the unchanged application"
		case w == BaselinePasses && g.Outcome == Failed:
			res.Flag = "fails on the unchanged application"
		}
		out = append(out, res)
	}
	return out
}
