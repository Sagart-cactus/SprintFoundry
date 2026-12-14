package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/sagart-cactus/sprintfoundry/internal/skills"
)

// Roles a skill can be registered for.
const (
	RoleBuilder  = "builder"
	RoleReviewer = "reviewer"
)

// Input kinds for skills.
const (
	inputSkill     = "skill"
	inputSkillList = "skill-list"
)

// SkillRef names one skill archive by its digest.
type SkillRef struct {
	Name, Digest string
}

// SkillList is the skills one role uses in a job.
type SkillList []SkillRef

// sortedJSON is the canonical form of the list: sorted by name, as JSON.
func (l SkillList) sortedJSON() []byte {
	sorted := make(SkillList, len(l))
	copy(sorted, l)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	b, _ := json.Marshal(sorted) // strings only; cannot fail
	return b
}

// Digest is the sha256 digest of the list's sorted JSON, the address
// FreezeSkillList stores it under.
func (l SkillList) Digest() string { return Digest(l.sortedJSON()) }

// RegisteredSkill is one row of the skill registry. An empty Repository
// means the skill applies to the whole organisation.
type RegisteredSkill struct {
	Role, Repository, Name, Digest string
	AddedAt                        time.Time
}

// PutSkill registers a skill for a role, for one repository or, when
// repository is empty, the whole organisation. A skill of the same name is
// replaced.
func (s *Store) PutSkill(ctx context.Context, role, repository string, sk skills.Skill) error {
	if role != RoleBuilder && role != RoleReviewer {
		return fmt.Errorf("postgres: unknown skill role %q", role)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("postgres: put skill: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx,
		`INSERT INTO sf_inputs (digest, kind, content) VALUES ($1, $2, $3) ON CONFLICT (digest) DO NOTHING`,
		sk.Digest, inputSkill, sk.Archive); err != nil {
		return fmt.Errorf("postgres: store skill: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO sf_skills (role, repository, name, digest) VALUES ($1, $2, $3, $4)
		 ON CONFLICT (role, repository, name) DO UPDATE SET digest = EXCLUDED.digest, added_at = now()`,
		role, repository, sk.Name, sk.Digest); err != nil {
		return fmt.Errorf("postgres: register skill: %w", err)
	}
	return tx.Commit(ctx)
}

// RemoveSkill unregisters a skill. It returns ErrNotFound when there is none.
// Frozen skill lists of earlier jobs keep their archives.
func (s *Store) RemoveSkill(ctx context.Context, role, repository, name string) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM sf_skills WHERE role = $1 AND repository = $2 AND name = $3`, role, repository, name)
	if err != nil {
		return fmt.Errorf("postgres: remove skill: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%w: %s skill %q", ErrNotFound, role, name)
	}
	return nil
}

// RegisteredSkills lists the registry, ordered by role, repository and name.
func (s *Store) RegisteredSkills(ctx context.Context) ([]RegisteredSkill, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT role, repository, name, digest, added_at FROM sf_skills ORDER BY role, repository, name`)
	if err != nil {
		return nil, fmt.Errorf("postgres: list skills: %w", err)
	}
	defer rows.Close()
	var out []RegisteredSkill
	for rows.Next() {
		var r RegisteredSkill
		if err := rows.Scan(&r.Role, &r.Repository, &r.Name, &r.Digest, &r.AddedAt); err != nil {
			return nil, fmt.Errorf("postgres: list skills: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ResolveSkills returns the skills a role uses for a repository: the
// organisation's, then the repository's, a repository skill replacing an
// organisation skill of the same name. The list is sorted by name.
func (s *Store) ResolveSkills(ctx context.Context, role, repository string) (SkillList, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT ON (name) name, digest FROM sf_skills
		 WHERE role = $1 AND repository IN ('', $2)
		 ORDER BY name, repository DESC`, role, repository)
	if err != nil {
		return nil, fmt.Errorf("postgres: resolve skills: %w", err)
	}
	defer rows.Close()
	var out SkillList
	for rows.Next() {
		var r SkillRef
		if err := rows.Scan(&r.Name, &r.Digest); err != nil {
			return nil, fmt.Errorf("postgres: resolve skills: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// FreezeSkillList stores a skill list as an input and returns its digest.
func (s *Store) FreezeSkillList(ctx context.Context, l SkillList) (string, error) {
	return s.PutInput(ctx, inputSkillList, l.sortedJSON())
}

// SkillList reads a frozen skill list.
func (s *Store) SkillList(ctx context.Context, digest string) (SkillList, error) {
	b, err := s.GetInput(ctx, digest)
	if err != nil {
		return nil, err
	}
	var l SkillList
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("postgres: skill list %s: %w", digest, err)
	}
	return l, nil
}

// SkillArchive reads a stored skill archive and checks it again.
func (s *Store) SkillArchive(ctx context.Context, digest string) (skills.Skill, error) {
	b, err := s.GetInput(ctx, digest)
	if err != nil {
		return skills.Skill{}, err
	}
	sk, err := skills.FromArchive(b)
	if err != nil {
		return skills.Skill{}, fmt.Errorf("postgres: skill %s: %w", digest, err)
	}
	return sk, nil
}
