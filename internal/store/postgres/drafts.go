package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Draft is a check suite and interface notes drafted for an issue, as a
// person was shown them. Digest is the approval digest the person was given;
// it covers the repository, the issue, the issue text, the notes, the suite,
// the run spec, the skill lists, the base branch and the base commit (see
// design 0011).
type Draft struct {
	Digest     string
	Repository string
	// Source and IssueRef name the issue: #42 on GitHub, ENG-123 on Linear.
	Source, IssueRef string
	// IssueUID is Linear's own ID for the issue, which stays the same when
	// its identifier changes; empty for a GitHub issue.
	IssueUID string
	// IssueDigest is the digest of the issue text alone.
	IssueDigest string
	// Base is the commit the draft was checked against, on BaseBranch. A job
	// approved from the draft is built on it.
	Base, BaseBranch string
	// CriteriaDigest and SuiteDigest name stored inputs: the issue text with
	// the notes, and the suite without baseline fields.
	CriteriaDigest, SuiteDigest string
	// RunSpecDigest names the stored run spec the draft was made and run
	// against.
	RunSpecDigest string
	// Interface and Rationale are the cleaned notes and rationale.
	Interface, Rationale string
	// BuilderSkills and ReviewerSkills are frozen skill list digests; empty
	// means none.
	BuilderSkills, ReviewerSkills string
	// Baseline is what each check did on the unchanged application, as JSON.
	Baseline  json.RawMessage
	CreatedAt time.Time
}

// PutDraft stores a draft under its digest. Storing a digest again replaces
// the whole row with the draft as it was shown last: a draft with the same
// digest has the same frozen fields, and the rest (the rationale, the
// baseline, a Linear identifier that changed) is what the person saw last.
// The reader checks the row against its digest.
func (s *Store) PutDraft(ctx context.Context, d Draft) error {
	if d.Digest == "" {
		return errors.New("postgres: a draft needs a digest")
	}
	baseline := d.Baseline
	if len(baseline) == 0 {
		baseline = json.RawMessage(`[]`)
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO sf_drafts (digest, repository, source, issue_ref, issue_digest, base, base_branch, criteria_digest,
		                        suite_digest, interface, rationale, builder_skills, reviewer_skills, baseline, runspec_digest, issue_uid)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		 ON CONFLICT (digest) DO UPDATE SET repository = EXCLUDED.repository, source = EXCLUDED.source, issue_ref = EXCLUDED.issue_ref,
		   issue_uid = EXCLUDED.issue_uid, issue_digest = EXCLUDED.issue_digest, base = EXCLUDED.base, base_branch = EXCLUDED.base_branch,
		   criteria_digest = EXCLUDED.criteria_digest, suite_digest = EXCLUDED.suite_digest, interface = EXCLUDED.interface,
		   rationale = EXCLUDED.rationale, builder_skills = EXCLUDED.builder_skills, reviewer_skills = EXCLUDED.reviewer_skills,
		   baseline = EXCLUDED.baseline, runspec_digest = EXCLUDED.runspec_digest, created_at = now()`,
		d.Digest, d.Repository, d.Source, d.IssueRef, d.IssueDigest, d.Base, d.BaseBranch, d.CriteriaDigest,
		d.SuiteDigest, d.Interface, d.Rationale, d.BuilderSkills, d.ReviewerSkills, []byte(baseline), d.RunSpecDigest, d.IssueUID)
	if err != nil {
		return fmt.Errorf("postgres: store draft: %w", err)
	}
	return nil
}

// GetDraft returns the draft stored under digest, or ErrNotFound.
func (s *Store) GetDraft(ctx context.Context, digest string) (Draft, error) {
	d := Draft{Digest: digest}
	var baseline []byte
	err := s.pool.QueryRow(ctx,
		`SELECT repository, source, issue_ref, issue_digest, base, base_branch, criteria_digest, suite_digest,
		        interface, rationale, builder_skills, reviewer_skills, baseline, created_at, runspec_digest, issue_uid
		 FROM sf_drafts WHERE digest = $1`, digest).
		Scan(&d.Repository, &d.Source, &d.IssueRef, &d.IssueDigest, &d.Base, &d.BaseBranch, &d.CriteriaDigest, &d.SuiteDigest,
			&d.Interface, &d.Rationale, &d.BuilderSkills, &d.ReviewerSkills, &baseline, &d.CreatedAt, &d.RunSpecDigest, &d.IssueUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Draft{}, ErrNotFound
	}
	if err != nil {
		return Draft{}, fmt.Errorf("postgres: read draft: %w", err)
	}
	d.Baseline = baseline
	return d, nil
}
