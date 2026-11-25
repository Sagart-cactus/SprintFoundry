package evidence

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sagart-cactus/sprintfoundry/internal/checks"
	"github.com/sagart-cactus/sprintfoundry/internal/signer"
)

func h(c string) string { return strings.Repeat(c, 64) }

func report(outcomes ...checks.Outcome) checks.Report {
	r := checks.Report{Result: checks.Passed}
	for i, o := range outcomes {
		r.Checks = append(r.Checks, checks.CheckGrade{ID: "check-" + string(rune('a'+i)), Criterion: "c", Outcome: o})
	}
	return r
}

func evaluation(outcomes ...checks.Outcome) Evaluation {
	return Evaluation{
		ImageName: "local/invoices", ImageDigest: h("1"), DigestKind: ImageConfig,
		CriteriaDigest: "sha256:" + h("2"), SuiteDigest: "sha256:" + h("3"), RunSpecDigest: "sha256:" + h("4"),
		RunnerImage: h("5"), Repository: "local/invoices",
		Commit: strings.Repeat("a", 40), Tree: strings.Repeat("b", 40),
		RunID: "run-1", Purpose: signer.PurposeDemo,
		FinishedAt: time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC),
		NameKey:    []byte("a controller secret of 32 bytes!"),
		Report:     report(outcomes...),
		Check:      CheckRelease,
	}
}

func TestEvidenceRecordsWhatKindOfCheckItWas(t *testing.T) {
	e := evaluation(checks.Passed)
	e.Check = CheckPullRequest
	st, err := NewEvidence(e)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := st.Marshal()
	_, result, err := ParseTestResult(payload)
	if err != nil {
		t.Fatal(err)
	}
	if run, _ := result.Config("run"); run.Annotations["check"] != "pull-request" {
		t.Errorf("check annotation = %q", run.Annotations["check"])
	}
	e.Check = ""
	if _, err := NewEvidence(e); err == nil {
		t.Error("evidence without a check kind was built")
	}
}

func TestEvidenceResultFollowsTheChecks(t *testing.T) {
	tests := []struct {
		name     string
		outcomes []checks.Outcome
		want     string
	}{
		{"all passed", []checks.Outcome{checks.Passed, checks.Passed}, "PASSED"},
		{"one failed", []checks.Outcome{checks.Passed, checks.Failed}, "FAILED"},
		{"one inconclusive", []checks.Outcome{checks.Passed, checks.Inconclusive}, "FAILED"},
		{"failed outranks inconclusive", []checks.Outcome{checks.Inconclusive, checks.Failed}, "FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := evaluation(tt.outcomes...)
			// A report whose headline disagrees with its checks must not
			// produce a pass: the statement is derived from the checks.
			e.Report.Result = checks.Passed
			st, err := NewEvidence(e)
			if err != nil {
				t.Fatal(err)
			}
			payload, _ := st.Marshal()
			_, pred, err := ParseTestResult(payload)
			if err != nil {
				t.Fatal(err)
			}
			if pred.Result != tt.want {
				t.Errorf("result = %s, want %s", pred.Result, tt.want)
			}
			if got := len(pred.PassedTests) + len(pred.WarnedTests) + len(pred.FailedTests); got != len(tt.outcomes) {
				t.Errorf("%d checks listed, want %d", got, len(tt.outcomes))
			}
		})
	}
}

func TestEvidenceCarriesEveryBinding(t *testing.T) {
	e := evaluation(checks.Passed)
	e.ReviewRequired = []string{"change touches test_app.py", "change touches Dockerfile"}
	st, err := NewEvidence(e)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := st.Marshal()
	parsed, pred, err := ParseTestResult(payload)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Subject[0].Digest["sha256"] != h("1") || parsed.Subject[0].Annotations["digestKind"] != "image-config" ||
		parsed.Subject[0].Annotations["purpose"] != "demo" {
		t.Errorf("subject = %+v", parsed.Subject[0])
	}
	if purpose, err := signer.StatementPurpose(payload); err != nil || purpose != signer.PurposeDemo {
		t.Errorf("a signer reads purpose %q, %v from the statement", purpose, err)
	}
	for _, d := range pred.Configuration {
		if d.URI == "" && len(d.Digest) == 0 {
			t.Errorf("descriptor %q has neither a uri nor a digest", d.Name)
		}
		if len(d.Digest) > 1 {
			t.Errorf("descriptor %q mixes digests of different objects: %v", d.Name, d.Digest)
		}
	}
	want := map[string]string{"criteria": h("2"), "check-suite": h("3"), "run-spec": h("4"), "runner-image": h("5")}
	for name, digest := range want {
		d, ok := pred.Config(name)
		if !ok || d.Digest["sha256"] != digest {
			t.Errorf("%s = %+v, want digest %s", name, d, digest)
		}
	}
	commit, _ := pred.Config("source-commit")
	tree, _ := pred.Config("source-tree")
	if commit.Digest["gitCommit"] != e.Commit || tree.Digest["gitTree"] != e.Tree || commit.Annotations["repository"] != "local/invoices" {
		t.Errorf("source = %+v %+v", commit, tree)
	}
	run, _ := pred.Config("run")
	if run.URI != "sprintfoundry:run/run-1" || run.Annotations["outcome"] != "passed" || run.Annotations["finishedAt"] != "2026-11-22T10:00:00Z" {
		t.Errorf("run = %+v", run)
	}
	if run.Annotations["reviewRequired"] != "change touches Dockerfile; change touches test_app.py" {
		t.Errorf("reviewRequired = %q", run.Annotations["reviewRequired"])
	}

	// The same evaluation always gives the same bytes, so its digest is stable.
	again, _ := NewEvidence(e)
	againPayload, _ := again.Marshal()
	if Digest(payload) != Digest(againPayload) {
		t.Error("the same evaluation produced two different statements")
	}
}

func TestEvidenceNamesTheBuilderSkills(t *testing.T) {
	e := evaluation(checks.Passed)
	e.BuilderSkills = "sha256:" + h("6")
	st, err := NewEvidence(e)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := st.Marshal()
	_, pred, err := ParseTestResult(payload)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := pred.Config("builder-skills")
	if !ok || len(d.Digest) != 1 || d.Digest["sha256"] != h("6") {
		t.Errorf("builder-skills = %+v, %v; want digest %s", d, ok, h("6"))
	}
	// It follows the run spec, the other input frozen with the job.
	var names []string
	for _, c := range pred.Configuration {
		names = append(names, c.Name)
	}
	want := "criteria check-suite run-spec builder-skills runner-image source-commit source-tree run"
	if got := strings.Join(names, " "); got != want {
		t.Errorf("configuration %s, want %s", got, want)
	}
}

// A job without builder skills signs exactly the statement it signed before
// skills existed: the digests below are of statements made before the field
// was added.
func TestEvidenceWithoutSkillsIsUnchanged(t *testing.T) {
	for want, e := range map[string]Evaluation{
		"sha256:00a6868f4f3aabb1623137ce01fc0d0252083aba4c93889a59f56c4fb2ea5a8f": evaluation(checks.Passed),
		"sha256:411fbcfa9572ad7727a3e74d509ef8aced0d8e12fb38a75896e093cd29d2e439": evaluation(checks.Passed, checks.Failed),
	} {
		st, err := NewEvidence(e)
		if err != nil {
			t.Fatal(err)
		}
		payload, _ := st.Marshal()
		if got := Digest(payload); got != want {
			t.Errorf("statement %s, want %s:\n%s", got, want, payload)
		}
		if strings.Contains(string(payload), "builder-skills") {
			t.Errorf("a statement without builder skills names them:\n%s", payload)
		}
	}
}

func TestEvidenceRefusesIncompleteInput(t *testing.T) {
	breakers := map[string]func(*Evaluation){
		"tag instead of digest":    func(e *Evaluation) { e.ImageDigest = "latest" },
		"unknown digest kind":      func(e *Evaluation) { e.DigestKind = "tag" },
		"missing suite digest":     func(e *Evaluation) { e.SuiteDigest = "" },
		"short criteria digest":    func(e *Evaluation) { e.CriteriaDigest = "sha256:abc" },
		"missing run spec digest":  func(e *Evaluation) { e.RunSpecDigest = "" },
		"runner image by name":     func(e *Evaluation) { e.RunnerImage = "runner:latest" },
		"abbreviated commit":       func(e *Evaluation) { e.Commit = "abc1234" },
		"missing tree":             func(e *Evaluation) { e.Tree = "" },
		"missing run ID":           func(e *Evaluation) { e.RunID = "" },
		"unknown purpose":          func(e *Evaluation) { e.Purpose = "staging" },
		"missing finish time":      func(e *Evaluation) { e.FinishedAt = time.Time{} },
		"report without any check": func(e *Evaluation) { e.Report = checks.Report{Result: checks.Passed} },
		"no key for naming checks": func(e *Evaluation) { e.NameKey = nil },
		"a short naming key":       func(e *Evaluation) { e.NameKey = []byte("short") },
		"short builder skills":     func(e *Evaluation) { e.BuilderSkills = "sha256:abc" },
	}
	for name, breakIt := range breakers {
		t.Run(name, func(t *testing.T) {
			e := evaluation(checks.Passed)
			breakIt(&e)
			if _, err := NewEvidence(e); err == nil {
				t.Fatal("incomplete evaluation was accepted")
			}
		})
	}
}

func TestSignedStatementsNeverNameChecks(t *testing.T) {
	e := evaluation(checks.Passed, checks.Failed, checks.Inconclusive)
	e.Report.Checks[1].Holdout = true
	st, err := NewEvidence(e)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := st.Marshal()
	for _, g := range e.Report.Checks {
		if strings.Contains(string(payload), g.ID) {
			t.Errorf("the statement contains the check ID %q", g.ID)
		}
	}
	_, pred, _ := ParseTestResult(payload)
	if len(pred.WarnedTests) != 0 {
		t.Errorf("warnedTests = %v; an inconclusive check must not be listed as passed with warnings", pred.WarnedTests)
	}
	if len(pred.FailedTests) != 2 || len(pred.PassedTests) != 1 {
		t.Errorf("passed %v, failed %v", pred.PassedTests, pred.FailedTests)
	}
	// A holdout check does not even show its criterion.
	for _, name := range append(pred.PassedTests, pred.FailedTests...) {
		if !strings.HasPrefix(name, "c/") && !strings.HasPrefix(name, "holdout/") {
			t.Errorf("unexpected test name %q", name)
		}
	}
	holdouts := 0
	for _, name := range pred.FailedTests {
		if strings.HasPrefix(name, "holdout/") {
			holdouts++
		}
	}
	if holdouts != 1 {
		t.Errorf("failed tests %v: want exactly one named as a holdout", pred.FailedTests)
	}

	// Names depend on the suite and on the controller's key. Without the key
	// a reader cannot confirm a guessed check ID.
	key, grade := e.NameKey, e.Report.Checks[0]
	name := TestName(key, e.SuiteDigest, grade)
	if name == TestName(key, "sha256:"+h("4"), grade) {
		t.Error("the same check has the same name under another suite digest")
	}
	if name == TestName([]byte("another secret, also 32 bytes!!!"), e.SuiteDigest, grade) {
		t.Error("the name does not depend on the controller's key")
	}
	unkeyed := sha256.Sum256([]byte(e.SuiteDigest + "\x00" + grade.ID))
	if strings.HasSuffix(name, hex.EncodeToString(unkeyed[:])[:12]) {
		t.Error("the name is a plain hash that anyone can recompute from a guessed check ID")
	}

	inconclusive, _ := NewEvidence(evaluation(checks.Passed, checks.Inconclusive))
	raw, _ := inconclusive.Marshal()
	_, pred, _ = ParseTestResult(raw)
	if run, _ := pred.Config("run"); run.Annotations["outcome"] != "inconclusive" {
		t.Errorf("outcome = %q, want inconclusive", run.Annotations["outcome"])
	}
}

func decision(passed bool) Decision {
	return Decision{
		ImageName: "local/invoices", ImageDigest: h("1"), DigestKind: ImageConfig, Purpose: signer.PurposeDemo,
		VerifierID: "demo:ed25519:" + h("9"), ResourceURI: "local/invoices#demo",
		PolicyURI: "file:verify-policy.yaml", PolicyDigest: "sha256:" + h("6"),
		EvidenceDigest: "sha256:" + h("7"), Passed: passed,
		At: time.Date(2026, 11, 22, 10, 5, 0, 0, time.UTC),
	}
}

func TestDecisionIsAVerificationSummary(t *testing.T) {
	st, err := NewDecision(decision(true))
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := st.Marshal()

	// Field names are those of the SLSA verification summary v1 predicate.
	var raw map[string]any
	_ = json.Unmarshal(payload, &raw)
	pred := raw["predicate"].(map[string]any)
	for _, field := range []string{"verifier", "timeVerified", "resourceUri", "policy", "inputAttestations", "verificationResult", "verifiedLevels", "slsaVersion"} {
		if _, ok := pred[field]; !ok {
			t.Errorf("predicate is missing %q", field)
		}
	}
	if raw["predicateType"] != VerificationType {
		t.Errorf("predicateType = %v", raw["predicateType"])
	}

	_, vsa, err := ParseDecision(payload)
	if err != nil {
		t.Fatal(err)
	}
	if vsa.VerificationResult != "PASSED" || len(vsa.VerifiedLevels) != 1 || strings.HasPrefix(vsa.VerifiedLevels[0], "SLSA_") {
		t.Errorf("passed decision = %+v", vsa)
	}
	if vsa.Policy.Digest["sha256"] != h("6") || vsa.InputAttestations[0].Digest["sha256"] != h("7") {
		t.Errorf("bindings = %+v %+v", vsa.Policy, vsa.InputAttestations)
	}

	failed, _ := NewDecision(decision(false))
	failedPayload, _ := failed.Marshal()
	_, vsa, _ = ParseDecision(failedPayload)
	if vsa.VerificationResult != "FAILED" || len(vsa.VerifiedLevels) != 0 {
		t.Errorf("failed decision = %+v", vsa)
	}
}

func TestStatementsAreNotInterchangeable(t *testing.T) {
	ev, _ := NewEvidence(evaluation(checks.Passed))
	evPayload, _ := ev.Marshal()
	dec, _ := NewDecision(decision(true))
	decPayload, _ := dec.Marshal()

	if _, _, err := ParseDecision(evPayload); err == nil {
		t.Error("an evidence statement was read as a decision")
	}
	if _, _, err := ParseTestResult(decPayload); err == nil {
		t.Error("a decision was read as evidence")
	}
	for name, breakIt := range map[string]func(*Decision){
		"no policy digest":   func(d *Decision) { d.PolicyDigest = "" },
		"no evidence digest": func(d *Decision) { d.EvidenceDigest = "" },
		"no time":            func(d *Decision) { d.At = time.Time{} },
		"no resource":        func(d *Decision) { d.ResourceURI = "" },
		"tag as digest":      func(d *Decision) { d.ImageDigest = "v1.2.3" },
		"no purpose":         func(d *Decision) { d.Purpose = "" },
	} {
		d := decision(true)
		breakIt(&d)
		if _, err := NewDecision(d); err == nil {
			t.Errorf("%s: incomplete decision was accepted", name)
		}
	}
}
