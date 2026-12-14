package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/sagart-cactus/sprintfoundry/internal/skills"
	"github.com/sagart-cactus/sprintfoundry/internal/store/postgres"
)

// skillNamed builds a skill whose body is body, so two skills of one name
// can differ.
func skillNamed(t *testing.T, name, body string) skills.Skill {
	t.Helper()
	dir := t.TempDir()
	md := fmt.Sprintf("---\nname: %s\ndescription: Does %s.\n---\n\n%s\n", name, name, body)
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}
	sk, err := skills.Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return sk
}

func names(l postgres.SkillList) []string {
	var out []string
	for _, r := range l {
		out = append(out, r.Name)
	}
	return out
}

func TestSkillsResolveRepositoryOverOrganisation(t *testing.T) {
	s := open(t, freshURL(t))
	ctx := context.Background()
	const repo = "github.com/o/r"
	a, b := skillNamed(t, "a", "org a"), skillNamed(t, "b", "org b")
	b2, c := skillNamed(t, "b", "repo b"), skillNamed(t, "c", "repo c")
	for _, p := range []struct {
		repo string
		sk   skills.Skill
	}{{"", a}, {"", b}, {repo, b2}, {repo, c}} {
		if err := s.PutSkill(ctx, postgres.RoleBuilder, p.repo, p.sk); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ResolveSkills(ctx, postgres.RoleBuilder, repo)
	if err != nil {
		t.Fatal(err)
	}
	want := postgres.SkillList{{"a", a.Digest}, {"b", b2.Digest}, {"c", c.Digest}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("repository skills = %v, want %v", got, want)
	}
	got, _ = s.ResolveSkills(ctx, postgres.RoleBuilder, "github.com/o/other")
	want = postgres.SkillList{{"a", a.Digest}, {"b", b.Digest}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("other repository skills = %v, want %v", got, want)
	}
	if got, _ := s.ResolveSkills(ctx, postgres.RoleReviewer, repo); len(got) != 0 {
		t.Errorf("reviewer skills = %v, want none", got)
	}
	// Registering a name again replaces it.
	if err := s.PutSkill(ctx, postgres.RoleBuilder, "", skillNamed(t, "a", "org a again")); err != nil {
		t.Fatal(err)
	}
	reg, err := s.RegisteredSkills(ctx)
	if err != nil || len(reg) != 4 {
		t.Fatalf("RegisteredSkills = %v, %v; want 4 rows", reg, err)
	}
	if reg[0].Name != "a" || reg[0].Role != postgres.RoleBuilder || reg[0].Repository != "" || reg[0].AddedAt.IsZero() {
		t.Errorf("first row = %+v", reg[0])
	}
}

func TestRemoveSkill(t *testing.T) {
	s := open(t, freshURL(t))
	ctx := context.Background()
	sk := skillNamed(t, "a", "x")
	if err := s.PutSkill(ctx, postgres.RoleReviewer, "github.com/o/r", sk); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveSkill(ctx, postgres.RoleBuilder, "github.com/o/r", "a"); !errors.Is(err, postgres.ErrNotFound) {
		t.Errorf("other role: err = %v, want ErrNotFound", err)
	}
	if err := s.RemoveSkill(ctx, postgres.RoleReviewer, "github.com/o/r", "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveSkill(ctx, postgres.RoleReviewer, "github.com/o/r", "a"); !errors.Is(err, postgres.ErrNotFound) {
		t.Errorf("second removal: err = %v, want ErrNotFound", err)
	}
	// The archive stays readable for jobs that froze it.
	if got, err := s.SkillArchive(ctx, sk.Digest); err != nil || got.Name != "a" {
		t.Errorf("SkillArchive after removal = %+v, %v", got, err)
	}
}

func TestFrozenSkillListIsStableAndReadBack(t *testing.T) {
	s := open(t, freshURL(t))
	ctx := context.Background()
	a, b := skillNamed(t, "a", "x"), skillNamed(t, "b", "y")
	if err := s.PutSkill(ctx, postgres.RoleBuilder, "", a); err != nil {
		t.Fatal(err)
	}
	l1 := postgres.SkillList{{"a", a.Digest}, {"b", b.Digest}}
	l2 := postgres.SkillList{{"b", b.Digest}, {"a", a.Digest}}
	if l1.Digest() != l2.Digest() {
		t.Error("the digest depends on the order of the list")
	}
	d1, err := s.FreezeSkillList(ctx, l1)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := s.FreezeSkillList(ctx, l2)
	if err != nil || d1 != d2 || d1 != l1.Digest() {
		t.Fatalf("freeze digests %q, %q (err %v), want both %q", d1, d2, err, l1.Digest())
	}
	got, err := s.SkillList(ctx, d1)
	if err != nil || !reflect.DeepEqual(names(got), []string{"a", "b"}) {
		t.Fatalf("SkillList = %v, %v", got, err)
	}
	if other := (postgres.SkillList{{"a", a.Digest}}).Digest(); other == d1 {
		t.Error("different lists share a digest")
	}
	sk, err := s.SkillArchive(ctx, a.Digest)
	if err != nil || sk.Digest != a.Digest || sk.Name != "a" {
		t.Errorf("SkillArchive = %+v, %v", sk, err)
	}
	if _, err := s.SkillArchive(ctx, "sha256:missing"); !errors.Is(err, postgres.ErrNotFound) {
		t.Errorf("missing archive: err = %v, want ErrNotFound", err)
	}
}

// issueJob creates a job with an issue digest.
func issueJob(t *testing.T, s *postgres.Store, id string, issue int, criteria, issueText string) postgres.Job {
	t.Helper()
	r := newRun(t, s, "unused-"+id, "github.com/o/r", criteria)
	digest, err := s.PutInput(context.Background(), "issue", []byte(issueText))
	if err != nil {
		t.Fatal(err)
	}
	j := postgres.Job{ID: id, Repository: "github.com/o/r", Issue: issue, Base: "0123456789abcdef0123456789abcdef01234567", BaseBranch: "main",
		IssueDigest: digest, BuilderSkills: "sha256:b", ReviewerSkills: "sha256:r",
		Inputs: postgres.Run{CriteriaDigest: r.CriteriaDigest, SuiteDigest: r.SuiteDigest, RunSpecDigest: r.RunSpecDigest}}
	if err := s.CreateJob(context.Background(), j); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	return j
}

func TestAllowanceAndCapAreKeyedByIssueDigest(t *testing.T) {
	s := open(t, freshURL(t))
	ctx := context.Background()
	a := issueJob(t, s, "job-a", 1, "criteria one", "the issue")
	b := issueJob(t, s, "job-b", 2, "criteria two", "the issue")
	if a.Inputs.CriteriaDigest == b.Inputs.CriteriaDigest || a.IssueDigest != b.IssueDigest {
		t.Fatal("test setup: criteria must differ and issue text must match")
	}
	got, err := s.GetJob(ctx, "job-a")
	if err != nil || got.IssueDigest != a.IssueDigest || got.BuilderSkills != "sha256:b" || got.ReviewerSkills != "sha256:r" {
		t.Fatalf("GetJob = %+v, %v", got, err)
	}
	for _, id := range []string{"job-a", "job-b"} {
		if _, _, err := s.ClaimJob(ctx, "c-"+id, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"job-a", "job-b"} {
		if _, err := s.StartRound(ctx, id, "c-"+id, 1, 2); err != nil {
			t.Fatal(err)
		}
		if _, err := s.BeginAttempt(ctx, id, "c-"+id, 1, 10, 25, 2); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.StartRound(ctx, "job-a", "c-job-a", 2, 2); !errors.Is(err, postgres.ErrAllowanceUsed) {
		t.Errorf("third round across both jobs: err = %v, want ErrAllowanceUsed", err)
	}
	if _, err := s.BeginAttempt(ctx, "job-a", "c-job-a", 1, 10, 25, 2); !errors.Is(err, postgres.ErrRequestCapUsed) {
		t.Errorf("attempt over the shared cap: err = %v, want ErrRequestCapUsed", err)
	}
	if used, _ := s.EvaluationsUsed(ctx, a.Repository, a.IssueDigest); used != 2 {
		t.Errorf("evaluations used under the issue digest = %d, want 2", used)
	}
	if spent, _ := s.Spend(ctx, a.Repository, a.IssueDigest); spent != 20 {
		t.Errorf("requests reserved under the issue digest = %d, want 20", spent)
	}
	if used, _ := s.EvaluationsUsed(ctx, a.Repository, a.Inputs.CriteriaDigest); used != 0 {
		t.Errorf("evaluations under the criteria digest = %d, want 0", used)
	}
}

// A job created before issue digests existed has none, and keeps drawing on
// the allowance and cap keyed by its criteria.
func TestAJobWithoutIssueDigestKeepsItsCriteriaKey(t *testing.T) {
	s := open(t, freshURL(t))
	ctx := context.Background()
	a := newJob(t, s, "job-a", 1, "same criteria")
	if got, err := s.GetJob(ctx, "job-a"); err != nil || got.IssueDigest != "" || got.BuilderSkills != "" || got.ReviewerSkills != "" {
		t.Fatalf("GetJob = %+v, %v", got, err)
	}
	if _, _, err := s.ClaimJob(ctx, "c", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartRound(ctx, "job-a", "c", 1, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginAttempt(ctx, "job-a", "c", 1, 10, 25, 2); err != nil {
		t.Fatal(err)
	}
	if used, _ := s.EvaluationsUsed(ctx, a.Repository, a.Inputs.CriteriaDigest); used != 1 {
		t.Errorf("evaluations used = %d, want 1", used)
	}
	if spent, _ := s.Spend(ctx, a.Repository, a.Inputs.CriteriaDigest); spent != 10 {
		t.Errorf("requests reserved = %d, want 10", spent)
	}
}

func TestDraftingAndBuildingShareTheRequestCap(t *testing.T) {
	s := open(t, freshURL(t))
	ctx := context.Background()
	j := issueJob(t, s, "job-a", 1, "criteria", "the issue")
	if err := s.ReserveRequests(ctx, j.Repository, j.IssueDigest, 10, 25); err != nil {
		t.Fatal(err)
	}
	if err := s.ReserveRequests(ctx, j.Repository, j.IssueDigest, 10, 25); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ClaimJob(ctx, "c", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartRound(ctx, "job-a", "c", 1, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginAttempt(ctx, "job-a", "c", 1, 10, 25, 2); !errors.Is(err, postgres.ErrRequestCapUsed) {
		t.Fatalf("attempt after drafting used the cap: err = %v, want ErrRequestCapUsed", err)
	}
	if err := s.ReserveRequests(ctx, j.Repository, j.IssueDigest, 10, 25); !errors.Is(err, postgres.ErrRequestCapUsed) {
		t.Errorf("drafting over the cap: err = %v, want ErrRequestCapUsed", err)
	}
	if err := s.ReserveRequests(ctx, j.Repository, j.IssueDigest, 5, 25); err != nil {
		t.Errorf("a reservation that fits: %v", err)
	}
	if spent, _ := s.Spend(ctx, j.Repository, j.IssueDigest); spent != 25 {
		t.Errorf("requests reserved = %d, want 25", spent)
	}
}
