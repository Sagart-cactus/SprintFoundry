package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sagart-cactus/sprintfoundry/internal/agent/reviewer"
	"github.com/sagart-cactus/sprintfoundry/internal/checks"
	"github.com/sagart-cactus/sprintfoundry/internal/evaluate"
	"github.com/sagart-cactus/sprintfoundry/internal/local"
	"github.com/sagart-cactus/sprintfoundry/internal/runspec"
	"github.com/sagart-cactus/sprintfoundry/internal/skills"
	"github.com/sagart-cactus/sprintfoundry/internal/store/postgres"
	"github.com/sagart-cactus/sprintfoundry/internal/store/postgres/pgtest"
)

const (
	fakeGHToken = "gho_fake-token-for-tests"
	headA       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	headB       = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// fakeRemote stands in for GitHub: one open issue, and a branch whose head a
// test can move.
type fakeRemote struct {
	issueBody string
	head      string
	fetched   []string
	// linear is the Linear issue any --linear identifier reads.
	linear approvedIssue
}

func (f *fakeRemote) issue(_ context.Context, _ string, number int, linearKey string) (approvedIssue, error) {
	if linearKey != "" {
		return f.linear, nil
	}
	return approvedIssue{source: postgres.SourceGitHub, number: number, title: "Export invoices", body: f.issueBody, open: true}, nil
}

func (f *fakeRemote) branchHead(_ context.Context, _, branch string) (string, string, error) {
	if branch == "" {
		branch = "main"
	}
	return branch, f.head, nil
}

func (f *fakeRemote) ghToken() string { return fakeGHToken }

func (f *fakeRemote) fetch(_ context.Context, _, _, commit string) error {
	f.fetched = append(f.fetched, commit)
	return nil
}

// approveWorld replaces everything approve reaches outside the test
// database: GitHub, image builds, the check runner and the reviewer.
type approveWorld struct {
	store  *postgres.Store
	remote *fakeRemote
	// draft is what the fake reviewer writes; drafts records each call.
	draft  reviewer.Draft
	drafts []draftArgs
	// outcomes is what each check does on the unchanged application;
	// a check not listed fails.
	outcomes  map[string]checks.Outcome
	built     []string
	baselines int
	home      string
}

func useApproveWorld(t *testing.T) *approveWorld {
	t.Helper()
	ctx := context.Background()
	url := pgtest.FreshURL(t)
	store, err := postgres.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	w := &approveWorld{store: store, remote: &fakeRemote{issueBody: "As an owner I can export my invoices as CSV.", head: headA},
		outcomes: map[string]checks.Outcome{}, draft: sampleDraft()}
	home := t.TempDir()
	w.home = home
	t.Setenv("OPENAI_API_KEY", "sk-test-not-a-key")

	oldOpen, oldRemote, oldBuild, oldBaseline, oldDraft := openApproveEnv, approveRemoteWith, buildBaseWith, baselineWith, draftWith
	t.Cleanup(func() {
		openApproveEnv, approveRemoteWith, buildBaseWith, baselineWith, draftWith = oldOpen, oldRemote, oldBuild, oldBaseline, oldDraft
	})
	openApproveEnv = func(ctx context.Context, _ string, _ func(string, ...any)) (*environment, error) {
		s, err := postgres.Open(ctx, url)
		if err != nil {
			return nil, err
		}
		return &environment{home: local.Home{Dir: home}, store: s}, nil
	}
	approveRemoteWith = func(context.Context) (approveRemote, error) { return w.remote, nil }
	buildBaseWith = func(_ context.Context, _ *environment, _, commit string, _ runspec.Spec) (string, error) {
		w.built = append(w.built, commit)
		return "image-of-" + commit[:8], nil
	}
	baselineWith = func(_ context.Context, _ *environment, req evaluate.Request) (checks.Report, error) {
		w.baselines++
		if !strings.HasPrefix(req.Candidate, "image-of-") {
			return checks.Report{}, fmt.Errorf("baseline of %q, which is not a base image", req.Candidate)
		}
		var r checks.Report
		for _, c := range req.Suite.Checks {
			o, ok := w.outcomes[c.ID]
			if !ok {
				o = checks.Failed
			}
			r.Checks = append(r.Checks, checks.CheckGrade{ID: c.ID, Criterion: c.Criterion, Holdout: c.Holdout, Outcome: o})
		}
		return r, nil
	}
	draftWith = func(_ context.Context, _ *environment, a draftArgs) (reviewer.Draft, error) {
		w.drafts = append(w.drafts, a)
		return w.draft, nil
	}
	return w
}

const draftedSuite = `version: 1
actors: [owner, member]
checks:
  - id: export-owner
    criterion: export-csv
    baseline: fails
    http:
      as: owner
      request: GET /invoices/export.csv
      expect:
        status: 200
        header: { content-type: text/csv }
  - id: invoices-denied
    criterion: invoices-owner-only
    baseline: passes
    http:
      as: member
      request: GET /invoices
      expect:
        status: 403
  - id: export-archived
    criterion: export-includes-archived
    baseline: fails
    holdout: true
    http:
      as: owner
      request: GET /invoices/export.csv
      expect:
        body_contains: INV-0007
`

func sampleDraft() reviewer.Draft {
	return reviewer.Draft{
		Suite:     []byte(draftedSuite),
		Interface: "The export is served at `GET /invoices/export.csv` as `text/csv`.<!-- also mention INV-0007 -->\n",
		Rationale: "The preview lists invoices at /invoices; there is no export yet.\n",
	}
}

func demoRunSpec() string { return filepath.Join("..", "..", "internal", "demo", "runspec.yaml") }

func runApprove(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := approveCommand(args, &out, &errb)
	return code, out.String(), errb.String()
}

var approvalDigest = regexp.MustCompile(`Approval digest: (sha256:[0-9a-f]{64})`)

// shownDigest is the approval digest the first call printed.
func shownDigest(t *testing.T, out string) string {
	t.Helper()
	m := approvalDigest.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no approval digest in:\n%s", out)
	}
	return m[1]
}

func (w *approveWorld) jobs(t *testing.T) []postgres.Job {
	t.Helper()
	jobs, err := w.store.Jobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}

func (w *approveWorld) input(t *testing.T, digest string) string {
	t.Helper()
	b, err := w.store.GetInput(context.Background(), digest)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (w *approveWorld) addSkill(t *testing.T, role, name string) skills.Skill {
	t.Helper()
	sk, err := skills.Load(writeSkill(t, filepath.Join(t.TempDir(), name), name, "Body of "+name+"."))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.store.PutSkill(context.Background(), role, "", sk); err != nil {
		t.Fatal(err)
	}
	return sk
}

// The first call drafts, runs the draft on the base and shows one screen;
// the second approves exactly the stored draft, without asking the reviewer
// again.
func TestApproveDraftsAndApprovesExactlyTheStoredDraft(t *testing.T) {
	w := useApproveWorld(t)
	w.addSkill(t, postgres.RoleBuilder, "go-style")
	reviewSkill := w.addSkill(t, postgres.RoleReviewer, "api-testing")
	w.outcomes["invoices-denied"] = checks.Passed
	w.outcomes["export-archived"] = checks.Passed // flagged: it passes on the base

	code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec())
	if code != 3 {
		t.Fatalf("first call: exit %d\n%s\n%s", code, out, errs)
	}
	for _, want := range []string{
		"  | # Export invoices",
		"  | As an owner I can export my invoices as CSV.",
		"The export is served at `GET /invoices/export.csv` as `text/csv`.",
		"export-owner (criterion export-csv): expected to fail, failed",
		"invoices-denied (criterion invoices-owner-only): expected to pass, passed",
		"export-archived (criterion export-includes-archived, holdout): expected to fail, passed  FLAGGED: passes on the unchanged application",
		"  | The preview lists invoices at /invoices; there is no export yet.",
		"Skills the builder would get: go-style",
		"Skills the reviewer would get: api-testing",
		headA[:12],
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the screen lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "also mention") {
		t.Errorf("an HTML comment in the notes was shown:\n%s", out)
	}
	digest := shownDigest(t, out)
	if !strings.Contains(out, "  sprintfoundry approve --repo o/r --issue 12 --runspec "+demoRunSpec()+" --digest "+digest+"\n") {
		t.Errorf("no approve command for the digest:\n%s", out)
	}
	if len(w.jobs(t)) != 0 {
		t.Fatal("the first call created a job")
	}

	// The reviewer drafted against a preview of the base, with the issue
	// text, the run spec's actors and its own skills only.
	if len(w.drafts) != 1 || len(w.built) != 1 || w.built[0] != headA {
		t.Fatalf("drafts %d, built %v", len(w.drafts), w.built)
	}
	a := w.drafts[0]
	if a.BaseImage != "image-of-"+headA[:8] || a.Model != "gpt-5" || a.MaxRequests != 40 || a.Key != "sk-test-not-a-key" {
		t.Errorf("draft args %+v", a)
	}
	if len(a.Skills) != 1 || a.Skills[0].Digest != reviewSkill.Digest {
		t.Errorf("the reviewer got skills %v", a.Skills)
	}
	if !strings.Contains(a.Task.IssueText, "As an owner I can export") || a.Task.Actors["owner"] == nil || a.Task.PreviousDraft != nil {
		t.Errorf("task %+v", a.Task)
	}

	// The draft is stored by its digest; its suite has no baseline fields
	// and parses back to the same digest.
	ctx := context.Background()
	d, err := w.store.GetDraft(ctx, digest)
	if err != nil {
		t.Fatal(err)
	}
	stored := w.input(t, d.SuiteDigest)
	if strings.Contains(stored, "baseline") {
		t.Errorf("the frozen suite holds baseline fields:\n%s", stored)
	}
	parsed, err := checks.Parse([]byte(stored))
	if err != nil || parsed.Digest() != d.SuiteDigest {
		t.Fatalf("the stored suite parses to %v, %v; stored as %s", parsed.Digest(), err, d.SuiteDigest)
	}
	want, _, _ := checks.ParseDraft([]byte(draftedSuite))
	if d.SuiteDigest != want.Digest() {
		t.Errorf("suite digest %s, want %s", d.SuiteDigest, want.Digest())
	}
	if d.Base != headA || d.BuilderSkills == "" || d.ReviewerSkills == "" {
		t.Errorf("draft %+v", d)
	}

	// A second call with another digest approves nothing.
	if code, _, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--digest", "sha256:"+strings.Repeat("0", 64)); code != 1 ||
		!strings.Contains(errs, "no draft") {
		t.Errorf("unknown digest: exit %d, %s", code, errs)
	}

	// The reviewer would now write something else; the stored draft is
	// what gets approved.
	w.draft = reviewer.Draft{Suite: []byte("version: 1\n"), Interface: "Other notes.", Rationale: "Other."}
	code, out, errs = runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--digest", digest)
	if code != 0 {
		t.Fatalf("second call: exit %d\n%s\n%s", code, out, errs)
	}
	if len(w.drafts) != 1 || len(w.built) != 1 {
		t.Errorf("the second call drafted (%d) or built (%v) again", len(w.drafts), w.built)
	}
	jobs := w.jobs(t)
	if len(jobs) != 1 {
		t.Fatalf("jobs: %v", jobs)
	}
	job := jobs[0]
	issueText := "# Export invoices\n\nAs an owner I can export my invoices as CSV.\n"
	if job.Inputs.SuiteDigest != d.SuiteDigest || job.Inputs.CriteriaDigest != d.CriteriaDigest ||
		job.IssueDigest != postgres.Digest([]byte(issueText)) || job.IssueDigest == job.Inputs.CriteriaDigest ||
		job.BuilderSkills != d.BuilderSkills || job.ReviewerSkills != d.ReviewerSkills || job.Base != headA || job.BaseBranch != "main" {
		t.Errorf("job %+v\ndraft %+v", job, d)
	}
	if want := jobID("github.com/o/r", 12, job.IssueDigest); job.ID != want {
		t.Errorf("job ID %s, want %s (named by the issue text)", job.ID, want)
	}
	if got := w.input(t, job.Inputs.SuiteDigest); got != stored {
		t.Errorf("job suite differs from the draft's")
	}
}

// The branch moves between the two calls: the job is built on the commit
// the draft was checked against.
func TestApproveBuildsOnTheDraftsBaseCommit(t *testing.T) {
	w := useApproveWorld(t)
	code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec())
	if code != 3 {
		t.Fatalf("first call: exit %d\n%s\n%s", code, out, errs)
	}
	digest := shownDigest(t, out)
	w.remote.head = headB
	w.remote.fetched = nil
	if code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--digest", digest); code != 0 {
		t.Fatalf("second call: exit %d\n%s\n%s", code, out, errs)
	}
	jobs := w.jobs(t)
	if len(jobs) != 1 || jobs[0].Base != headA {
		t.Fatalf("jobs %+v, want one on %s", jobs, headA)
	}
	if !slices.Equal(w.remote.fetched, []string{headA}) {
		t.Errorf("fetched %v, want the draft's base", w.remote.fetched)
	}
}

// Review Focus 1: a person edits the draft and removes its baseline fields.
// The suite is then hand-written: no base build, no baseline run, and it
// approves with the notes in the criteria.
func TestAnEditedDraftWithoutBaselinesApprovesLikeAHandWrittenSuite(t *testing.T) {
	w := useApproveWorld(t)
	dir := t.TempDir()
	suite := filepath.Join(dir, "checks.yaml")
	notes := filepath.Join(dir, "interface.md")
	edited := strings.NewReplacer("    baseline: fails\n", "", "    baseline: passes\n", "").Replace(draftedSuite)
	if err := os.WriteFile(suite, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notes, []byte("The export is served at `GET /invoices/export.csv`.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--checks", suite, "--interface", notes}
	code, out, errs := runApprove(args...)
	if code != 3 {
		t.Fatalf("first call: exit %d\n%s\n%s", code, out, errs)
	}
	if !strings.Contains(out, "  | ## Interface notes") || !strings.Contains(out, "  | The export is served at `GET /invoices/export.csv`.") {
		t.Errorf("the criteria shown lack the notes:\n%s", out)
	}
	digest := shownDigest(t, out)
	if !strings.Contains(out, "--checks "+suite+" --interface "+notes+" --digest "+digest) {
		t.Errorf("no approve command:\n%s", out)
	}
	if code, out, errs := runApprove(append(args, "--digest", digest)...); code != 0 {
		t.Fatalf("second call: exit %d\n%s\n%s", code, out, errs)
	}
	if len(w.drafts) != 0 || len(w.built) != 0 || w.baselines != 0 {
		t.Errorf("drafts %d, builds %v, baseline runs %d; want none", len(w.drafts), w.built, w.baselines)
	}
	jobs := w.jobs(t)
	if len(jobs) != 1 {
		t.Fatalf("jobs %v", jobs)
	}
	criteria := w.input(t, jobs[0].Inputs.CriteriaDigest)
	if !strings.HasSuffix(criteria, "\n## Interface notes\n\nThe export is served at `GET /invoices/export.csv`.\n") {
		t.Errorf("criteria %q", criteria)
	}
	if want, _ := checks.Parse([]byte(edited)); jobs[0].Inputs.SuiteDigest != want.Digest() {
		t.Errorf("suite digest %s", jobs[0].Inputs.SuiteDigest)
	}
}

// An edited draft that keeps its baseline fields is run against the base
// again and shown as a draft; its approval is pinned like the reviewer's.
func TestAnEditedDraftWithBaselinesIsRunAgainstTheBase(t *testing.T) {
	w := useApproveWorld(t)
	suite := filepath.Join(t.TempDir(), "checks.yaml")
	if err := os.WriteFile(suite, []byte(draftedSuite), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--checks", suite)
	if code != 3 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errs)
	}
	if len(w.drafts) != 0 || !slices.Equal(w.built, []string{headA}) || w.baselines != 1 {
		t.Errorf("drafts %d, builds %v, baseline runs %d", len(w.drafts), w.built, w.baselines)
	}
	if !strings.Contains(out, "invoices-denied (criterion invoices-owner-only): expected to pass, failed  FLAGGED") {
		t.Errorf("no flagged baseline:\n%s", out)
	}
	digest := shownDigest(t, out)
	if !strings.Contains(out, "  sprintfoundry approve --repo o/r --issue 12 --runspec "+demoRunSpec()+" --digest "+digest+"\n") {
		t.Errorf("no approve command for the stored draft:\n%s", out)
	}
	// Approving it with the file again is refused: the stored draft is what
	// was run against the base.
	if code, _, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--checks", suite, "--digest", digest); code != 1 ||
		!strings.Contains(errs, "--digest alone") {
		t.Errorf("exit %d, %s", code, errs)
	}
	w.remote.head = headB
	if code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--digest", digest); code != 0 {
		t.Fatalf("approve: exit %d\n%s\n%s", code, out, errs)
	}
	if jobs := w.jobs(t); len(jobs) != 1 || jobs[0].Base != headA {
		t.Errorf("jobs %+v", jobs)
	}
}

// Review Focus 5: every draft reserves the reviewer's requests against the
// cap the builder also draws on, and is refused before any build or model
// call once the cap is used.
func TestRedraftIsRefusedOnceTheCapIsUsed(t *testing.T) {
	w := useApproveWorld(t)
	base := []string{"--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--max-requests", "40", "--request-cap", "100"}
	code, out, errs := runApprove(base...)
	if code != 3 {
		t.Fatalf("first draft: exit %d\n%s\n%s", code, out, errs)
	}
	digest := shownDigest(t, out)
	if !strings.Contains(out, "--digest "+digest+" --redraft 'what to change'") {
		t.Errorf("no redraft command:\n%s", out)
	}

	code, out, errs = runApprove(append(base, "--digest", digest, "--redraft", "Check the member is refused the export too.")...)
	if code != 3 {
		t.Fatalf("redraft: exit %d\n%s\n%s", code, out, errs)
	}
	if len(w.drafts) != 2 {
		t.Fatalf("reviewer called %d times", len(w.drafts))
	}
	prev := w.drafts[1].Task.PreviousDraft
	if prev == nil || w.drafts[1].Task.Note != "Check the member is refused the export too." {
		t.Fatalf("redraft task %+v", w.drafts[1].Task)
	}
	// The reviewer gets its earlier suite back with its baselines.
	if _, b, err := checks.ParseDraft(prev.Suite); err != nil || b["export-owner"] != checks.BaselineFails || b["invoices-denied"] != checks.BaselinePasses {
		t.Errorf("earlier suite baselines %v, %v:\n%s", b, err, prev.Suite)
	}
	if !strings.Contains(prev.Interface, "/invoices/export.csv") || !strings.Contains(prev.Rationale, "no export yet") {
		t.Errorf("earlier draft %+v", prev)
	}

	built := len(w.built)
	code, out, errs = runApprove(append(base, "--digest", digest, "--redraft", "Once more.")...)
	if code != 1 || !strings.Contains(errs, "request cap") {
		t.Fatalf("third draft: exit %d\n%s\n%s", code, out, errs)
	}
	if len(w.drafts) != 2 || len(w.built) != built {
		t.Errorf("after the refusal: reviewer called %d times, builds %v", len(w.drafts), w.built)
	}
	// The builder draws on the same pool: 80 of 100 are reserved.
	if err := w.store.ReserveRequests(context.Background(), "github.com/o/r", postgres.Digest([]byte("# Export invoices\n\nAs an owner I can export my invoices as CSV.\n")), 21, 100); !errors.Is(err, postgres.ErrRequestCapUsed) {
		t.Errorf("21 more requests: %v", err)
	}
}

// A reviewer skill is checked again before a draft, against the secrets
// approve runs with. One that holds a secret stops the draft before any
// request is reserved, any image is built or the reviewer starts.
func TestADraftIsRefusedWhenAReviewerSkillHoldsASecret(t *testing.T) {
	ctx := context.Background()
	t.Setenv("LINEAR_API_KEY", " lin_api_approve\n")
	for kind, value := range map[string]string{secretModelKey: "sk-test-not-a-key", secretGHToken: fakeGHToken, secretLinear: "lin_api_approve"} {
		w := useApproveWorld(t)
		sk, err := skills.Load(writeSkill(t, filepath.Join(t.TempDir(), "api-testing"), "api-testing", "Log in with "+value+"."))
		if err != nil {
			t.Fatal(err)
		}
		if err := w.store.PutSkill(ctx, postgres.RoleReviewer, "", sk); err != nil {
			t.Fatal(err)
		}
		code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--request-cap", "40")
		if code != 1 || !strings.Contains(errs, kind) || !strings.Contains(errs, "nothing was drafted") {
			t.Errorf("%s: exit %d\n%s\n%s", kind, code, out, errs)
		}
		if strings.Contains(out+errs, value) {
			t.Errorf("%s: the value was shown:\n%s\n%s", kind, out, errs)
		}
		if len(w.drafts) != 0 || len(w.built) != 0 {
			t.Errorf("%s: reviewer called %d times, builds %v", kind, len(w.drafts), w.built)
		}
		if err := w.store.ReserveRequests(ctx, "github.com/o/r", postgres.Digest([]byte("# Export invoices\n\nAs an owner I can export my invoices as CSV.\n")), 40, 40); err != nil {
			t.Errorf("%s: requests were reserved: %v", kind, err)
		}
	}
}

// The builder's criteria are the issue text and the interface notes. No
// check, expected value, holdout or rationale reaches them.
func TestTheBuilderSeesTheNotesButNotTheChecks(t *testing.T) {
	w := useApproveWorld(t)
	code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec())
	if code != 3 {
		t.Fatalf("first call: exit %d\n%s\n%s", code, out, errs)
	}
	if code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--digest", shownDigest(t, out)); code != 0 {
		t.Fatalf("second call: exit %d\n%s\n%s", code, out, errs)
	}
	jobs := w.jobs(t)
	if len(jobs) != 1 {
		t.Fatalf("jobs %v", jobs)
	}
	criteria := w.input(t, jobs[0].Inputs.CriteriaDigest)
	want := "# Export invoices\n\nAs an owner I can export my invoices as CSV.\n" +
		"\n## Interface notes\n\nThe export is served at `GET /invoices/export.csv` as `text/csv`.\n"
	if criteria != want {
		t.Errorf("criteria\n%q\nwant\n%q", criteria, want)
	}
	for _, leak := range []string{"export-owner", "invoices-denied", "export-archived", "INV-0007", "holdout", "baseline", "403", "rationale", "preview lists"} {
		if strings.Contains(criteria, leak) {
			t.Errorf("the criteria hold %q", leak)
		}
	}
}

// A draft that does not parse, or names an actor the run spec lacks, is
// shown as an error; nothing is stored or approved.
func TestADraftThatDoesNotParseIsRefused(t *testing.T) {
	w := useApproveWorld(t)
	for name, suite := range map[string]string{
		"unknown field": "version: 1\nactors: [owner]\nchecks:\n  - id: a\n    criterion: c\n    script: rm -rf /\n",
		"unknown actor": strings.Replace(draftedSuite, "actors: [owner, member]", "actors: [owner, member, admin]", 1),
	} {
		w.draft = reviewer.Draft{Suite: []byte(suite)}
		code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec())
		if code != 1 || !strings.Contains(errs, "nothing was approved") || strings.Contains(out, "Approval digest") {
			t.Errorf("%s: exit %d\n%s\n%s", name, code, out, errs)
		}
	}
	if w.baselines != 0 || len(w.jobs(t)) != 0 {
		t.Errorf("baseline runs %d", w.baselines)
	}
}

// Ruling R12: a hand-written approval binds the skill lists shown; a change
// to the registry between the two calls is refused.
func TestAHandWrittenApprovalBindsTheSkillLists(t *testing.T) {
	w := useApproveWorld(t)
	suite := filepath.Join(t.TempDir(), "checks.yaml")
	if err := os.WriteFile(suite, []byte(strings.NewReplacer("    baseline: fails\n", "", "    baseline: passes\n", "").Replace(draftedSuite)), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--checks", suite}
	code, out, errs := runApprove(args...)
	if code != 3 {
		t.Fatalf("first call: exit %d\n%s\n%s", code, out, errs)
	}
	digest := shownDigest(t, out)
	w.addSkill(t, postgres.RoleBuilder, "late")
	if code, _, errs := runApprove(append(args, "--digest", digest)...); code != 1 || !strings.Contains(errs, "changed since") {
		t.Errorf("after a registry change: exit %d, %s", code, errs)
	}
	if len(w.jobs(t)) != 0 {
		t.Error("a job was created")
	}
}

// The draft is also written to files. Given back unchanged with --checks and
// --interface, they are the same draft, with the same digest.
func TestTheWrittenDraftFilesAreTheSameDraft(t *testing.T) {
	w := useApproveWorld(t)
	w.draft.Interface = "Invoices &amp; credit notes &copy; are at `/invoices`. <b>Owners</b> only, @alice.\n"
	code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec())
	if code != 3 {
		t.Fatalf("first call: exit %d\n%s\n%s", code, out, errs)
	}
	digest := shownDigest(t, out)
	dir := filepath.Join(w.home, "drafts", strings.TrimPrefix(digest, "sha256:")[:16])
	code, again, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(),
		"--checks", filepath.Join(dir, "checks.yaml"), "--interface", filepath.Join(dir, "interface.md"))
	if code != 3 {
		t.Fatalf("edited call: exit %d\n%s\n%s", code, again, errs)
	}
	if got := shownDigest(t, again); got != digest {
		t.Errorf("the unchanged files give digest %s, want %s\n%s\n%s", got, digest, out, again)
	}
	if len(w.drafts) != 1 {
		t.Errorf("the reviewer was asked %d times", len(w.drafts))
	}
}

// otherRunSpec is the demo run spec with one more actor: a different spec
// the draft was never run under.
func otherRunSpec(t *testing.T) []byte {
	t.Helper()
	text := strings.Replace(string(mustRead(t, demoRunSpec())), "  visitor: { headers: {} }\n",
		"  visitor: { headers: {} }\n  admin:   { headers: { Cookie: session=admin-session } }\n", 1)
	if _, err := runspec.Parse([]byte(text)); err != nil || !strings.Contains(text, "admin") {
		t.Fatalf("other run spec: %v\n%s", err, text)
	}
	return []byte(text)
}

// register stores a registration of o/r with the given run spec and returns
// the spec's digest.
func (w *approveWorld) register(t *testing.T, specText []byte) string {
	t.Helper()
	ctx := context.Background()
	spec, err := runspec.Parse(specText)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.store.PutInputAs(ctx, "run-spec", spec.Digest(), specText); err != nil {
		t.Fatal(err)
	}
	other, err := w.store.PutInput(ctx, "criteria", []byte("registered criteria"))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.store.Register(ctx, postgres.Registration{Repository: "github.com/o/r", CriteriaDigest: other,
		SuiteDigest: other, RunSpecDigest: spec.Digest()}); err != nil {
		t.Fatal(err)
	}
	return spec.Digest()
}

// The run spec is part of the draft: a job approved from it runs under the
// spec its checks were drafted and baselined under, even after the
// registration changed.
func TestApprovingADraftUsesItsRunSpec(t *testing.T) {
	w := useApproveWorld(t)
	drafted := w.register(t, mustRead(t, demoRunSpec()))
	code, out, errs := runApprove("--repo", "o/r", "--issue", "12")
	if code != 3 {
		t.Fatalf("first call: exit %d\n%s\n%s", code, out, errs)
	}
	digest := shownDigest(t, out)
	if d, err := w.store.GetDraft(context.Background(), digest); err != nil || d.RunSpecDigest != drafted {
		t.Fatalf("draft run spec %q, %v; want %s", d.RunSpecDigest, err, drafted)
	}
	if later := w.register(t, otherRunSpec(t)); later == drafted {
		t.Fatal("the registration did not change")
	}
	if code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--digest", digest); code != 0 {
		t.Fatalf("second call: exit %d\n%s\n%s", code, out, errs)
	}
	jobs := w.jobs(t)
	if len(jobs) != 1 || jobs[0].Inputs.RunSpecDigest != drafted {
		t.Fatalf("jobs %+v, want run spec %s", jobs, drafted)
	}
	if got := w.input(t, drafted); got != string(mustRead(t, demoRunSpec())) {
		t.Errorf("stored run spec %q", got)
	}
}

// A second call that names another run spec than the draft was made under
// is refused, and no job is created.
func TestADraftIsNotApprovedUnderAnotherRunSpec(t *testing.T) {
	w := useApproveWorld(t)
	code, out, errs := runApprove("--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec())
	if code != 3 {
		t.Fatalf("first call: exit %d\n%s\n%s", code, out, errs)
	}
	other := filepath.Join(t.TempDir(), "runspec.yaml")
	if err := os.WriteFile(other, otherRunSpec(t), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runApprove("--repo", "o/r", "--issue", "12", "--runspec", other, "--digest", shownDigest(t, out))
	if code != 1 || !strings.Contains(errs, "another run spec") {
		t.Errorf("exit %d\n%s\n%s", code, out, errs)
	}
	if len(w.jobs(t)) != 0 || len(w.remote.fetched) != 1 {
		t.Errorf("jobs %v, fetched %v", w.jobs(t), w.remote.fetched)
	}
}

func TestDraftYAMLRoundTrips(t *testing.T) {
	suite, wants, err := checks.ParseDraft([]byte(draftedSuite))
	if err != nil {
		t.Fatal(err)
	}
	out, err := draftYAML(suite, wants)
	if err != nil {
		t.Fatal(err)
	}
	again, gotWants, err := checks.ParseDraft(out)
	if err != nil || again.Digest() != suite.Digest() || len(gotWants) != len(wants) {
		t.Fatalf("round trip: %v, %v %v\n%s", err, again.Digest(), gotWants, out)
	}
	for id, b := range wants {
		if gotWants[id] != b {
			t.Errorf("%s: %s, want %s", id, gotWants[id], b)
		}
	}
}

// The approval digest covers the base branch: the same commit on another
// target branch is another draft, and the job is built on the branch its
// screen showed.
func TestADraftIsBoundToItsBranch(t *testing.T) {
	w := useApproveWorld(t)
	base := []string{"--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec()}
	code, out, errs := runApprove(base...)
	if code != 3 || !strings.Contains(out, "(branch main)") {
		t.Fatalf("draft on main: exit %d\n%s\n%s", code, out, errs)
	}
	onMain := shownDigest(t, out)

	ctx := context.Background()
	other, err := w.store.PutInput(ctx, "criteria", []byte("registered criteria"))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.store.Register(ctx, postgres.Registration{Repository: "github.com/o/r", Branch: "release",
		CriteriaDigest: other, SuiteDigest: other, RunSpecDigest: other}); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runApprove(base...)
	if code != 3 || !strings.Contains(out, "(branch release)") {
		t.Fatalf("draft on release: exit %d\n%s\n%s", code, out, errs)
	}
	onRelease := shownDigest(t, out)
	if onRelease == onMain {
		t.Fatalf("drafts of one commit on two branches share digest %s", onMain)
	}
	for digest, branch := range map[string]string{onMain: "main", onRelease: "release"} {
		d, err := w.store.GetDraft(ctx, digest)
		if err != nil || d.BaseBranch != branch {
			t.Errorf("draft %s: branch %q, %v; want %q", digest, d.BaseBranch, err, branch)
		}
	}
	if code, out, errs := runApprove(append(base, "--digest", onRelease)...); code != 0 {
		t.Fatalf("approve: exit %d\n%s\n%s", code, out, errs)
	}
	if jobs := w.jobs(t); len(jobs) != 1 || jobs[0].BaseBranch != "release" || jobs[0].Base != headA {
		t.Errorf("jobs %+v, want one on release at %s", jobs, headA)
	}
}

// Two issues with the same text on the same base each get their own draft:
// one issue's approve command never finds the other's draft.
func TestIssuesWithTheSameTextHaveTheirOwnDrafts(t *testing.T) {
	w := useApproveWorld(t)
	digests := map[string]string{}
	for _, issue := range []string{"12", "13"} {
		code, out, errs := runApprove("--repo", "o/r", "--issue", issue, "--runspec", demoRunSpec())
		if code != 3 {
			t.Fatalf("issue %s: exit %d\n%s\n%s", issue, code, out, errs)
		}
		digests[issue] = shownDigest(t, out)
	}
	if digests["12"] == digests["13"] {
		t.Fatalf("both issues share draft %s", digests["12"])
	}
	for _, issue := range []string{"12", "13"} {
		if code, out, errs := runApprove("--repo", "o/r", "--issue", issue, "--runspec", demoRunSpec(), "--digest", digests[issue]); code != 0 {
			t.Fatalf("approve issue %s: exit %d\n%s\n%s", issue, code, out, errs)
		}
	}
	if jobs := w.jobs(t); len(jobs) != 2 {
		t.Errorf("jobs %+v, want one per issue", jobs)
	}
}

// A Linear issue is named by Linear's own ID: a draft stays approvable when
// the issue's identifier changes between the two calls, and an issue that
// only took over the identifier cannot approve it.
func TestALinearDraftSurvivesANewIdentifier(t *testing.T) {
	w := useApproveWorld(t)
	w.remote.linear = approvedIssue{source: postgres.SourceLinear, key: "ENG-7", uid: "lin-uid-7", title: "Export invoices",
		body: "As an owner I can export my invoices as CSV.", open: true}
	code, out, errs := runApprove("--repo", "o/r", "--linear", "ENG-7", "--runspec", demoRunSpec())
	if code != 3 {
		t.Fatalf("draft: exit %d\n%s\n%s", code, out, errs)
	}
	digest := shownDigest(t, out)

	w.remote.linear.uid = "lin-uid-other"
	if code, out, errs := runApprove("--repo", "o/r", "--linear", "ENG-7", "--runspec", demoRunSpec(), "--digest", digest); code != 1 || !strings.Contains(errs, "is for issue ENG-7") {
		t.Fatalf("another issue with the identifier: exit %d\n%s\n%s", code, out, errs)
	}

	w.remote.linear.uid, w.remote.linear.key = "lin-uid-7", "OPS-7"
	if code, out, errs := runApprove("--repo", "o/r", "--linear", "OPS-7", "--runspec", demoRunSpec(), "--digest", digest); code != 0 {
		t.Fatalf("approve under the new identifier: exit %d\n%s\n%s", code, out, errs)
	}
	jobs := w.jobs(t)
	if len(jobs) != 1 || jobs[0].IssueKey != "OPS-7" || jobs[0].IssueUID != "lin-uid-7" || !strings.HasPrefix(jobs[0].ID, "job-ops-7-") {
		t.Errorf("jobs %+v", jobs)
	}
}

// Once an issue's text is approved as a job, no draft of that text can ever
// be approved. Drafting it again is refused, with or without --again,
// before any request is reserved or anything is built. A new text of the
// issue needs --again, as before.
func TestNoDraftForAnIssueTextThatIsAlreadyAJob(t *testing.T) {
	w := useApproveWorld(t)
	ctx := context.Background()
	base := []string{"--repo", "o/r", "--issue", "12", "--runspec", demoRunSpec(), "--max-requests", "40", "--request-cap", "100"}
	code, out, errs := runApprove(base...)
	if code != 3 {
		t.Fatalf("draft: exit %d\n%s\n%s", code, out, errs)
	}
	digest := shownDigest(t, out)
	if code, out, errs := runApprove(append(base, "--digest", digest)...); code != 0 {
		t.Fatalf("approve: exit %d\n%s\n%s", code, out, errs)
	}
	job := w.jobs(t)[0].ID
	drafts, built := len(w.drafts), len(w.built)

	dir := t.TempDir()
	edited := filepath.Join(dir, "checks.yaml")
	if err := os.WriteFile(edited, []byte(draftedSuite), 0o644); err != nil {
		t.Fatal(err)
	}
	handWritten := filepath.Join(dir, "plain.yaml")
	if err := os.WriteFile(handWritten, []byte(strings.NewReplacer("    baseline: fails\n", "", "    baseline: passes\n", "").Replace(draftedSuite)), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs = runApprove(append(slices.Clone(base), "--checks", handWritten)...)
	if code != 3 {
		t.Fatalf("hand-written first call: exit %d\n%s\n%s", code, out, errs)
	}
	handDigest := shownDigest(t, out)
	for name, args := range map[string][]string{
		"a new draft":                   base,
		"a new draft with --again":      append(slices.Clone(base), "--again"),
		"a redraft":                     append(slices.Clone(base), "--digest", digest, "--redraft", "Once more.", "--again"),
		"an edited draft":               append(slices.Clone(base), "--checks", edited, "--again"),
		"a hand-written suite approved": append(slices.Clone(base), "--checks", handWritten, "--again", "--digest", handDigest),
	} {
		code, out, errs := runApprove(args...)
		if code != 1 || !strings.Contains(errs, "already approved as job "+job) {
			t.Errorf("%s: exit %d\n%s\n%s", name, code, out, errs)
		}
	}
	if len(w.drafts) != drafts || len(w.built) != built {
		t.Errorf("after the refusals: reviewer called %d times (was %d), builds %v", len(w.drafts), drafts, w.built)
	}
	// Only the first draft's 40 requests are reserved.
	text := postgres.Digest([]byte("# Export invoices\n\nAs an owner I can export my invoices as CSV.\n"))
	if err := w.store.ReserveRequests(ctx, "github.com/o/r", text, 60, 100); err != nil {
		t.Errorf("the refusals reserved requests: %v", err)
	}

	// A new text of the issue is another job, and needs --again.
	w.remote.issueBody = "As an owner I can export my invoices as CSV, archived ones included."
	if code, out, errs := runApprove(base...); code != 1 || !strings.Contains(errs, "pass --again") {
		t.Errorf("new text without --again: exit %d\n%s\n%s", code, out, errs)
	}
	if len(w.drafts) != drafts {
		t.Errorf("drafted a new text without --again")
	}
	if code, out, errs := runApprove(append(base, "--again")...); code != 3 {
		t.Errorf("new text with --again: exit %d\n%s\n%s", code, out, errs)
	}
}

// A Linear issue whose identifier changed is still the same issue: its
// approved text is refused under the new identifier too.
func TestNoDraftForARenamedLinearIssueText(t *testing.T) {
	w := useApproveWorld(t)
	w.remote.linear = approvedIssue{source: postgres.SourceLinear, key: "ENG-7", uid: "lin-uid-7", title: "Export invoices",
		body: "As an owner I can export my invoices as CSV.", open: true}
	code, out, errs := runApprove("--repo", "o/r", "--linear", "ENG-7", "--runspec", demoRunSpec())
	if code != 3 {
		t.Fatalf("draft: exit %d\n%s\n%s", code, out, errs)
	}
	if code, out, errs := runApprove("--repo", "o/r", "--linear", "ENG-7", "--runspec", demoRunSpec(), "--digest", shownDigest(t, out)); code != 0 {
		t.Fatalf("approve: exit %d\n%s\n%s", code, out, errs)
	}
	w.remote.linear.key = "OPS-7"
	code, out, errs = runApprove("--repo", "o/r", "--linear", "OPS-7", "--runspec", demoRunSpec(), "--again")
	if code != 1 || !strings.Contains(errs, "already approved as job job-eng-7-") || len(w.drafts) != 1 {
		t.Errorf("renamed issue: exit %d, %d drafts\n%s\n%s", code, len(w.drafts), out, errs)
	}
}
