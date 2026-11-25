package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/sagart-cactus/sprintfoundry/internal/gitimport"
	"github.com/sagart-cactus/sprintfoundry/internal/skills"
	"github.com/sagart-cactus/sprintfoundry/internal/store/postgres"
)

// SkillSource reads frozen skill lists and the skills they name.
type SkillSource interface {
	SkillList(ctx context.Context, digest string) (postgres.SkillList, error)
	SkillArchive(ctx context.Context, digest string) (skills.Skill, error)
}

// emptyBlob is the Git blob ID of an empty file. An empty file carries
// nothing from a skill, so adding one is never a copy.
const emptyBlob = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"

// LoadSkills reads the skills of a frozen skill list, and the Git blob ID of
// every non-empty file in them, mapped to the name of its skill. An empty
// digest is a job without skills: nothing is loaded.
func LoadSkills(ctx context.Context, s SkillSource, digest string) ([]skills.Skill, map[string]string, error) {
	if digest == "" {
		return nil, nil, nil
	}
	list, err := s.SkillList(ctx, digest)
	if err != nil {
		return nil, nil, fmt.Errorf("controller: skill list %s: %w", short(digest), err)
	}
	var loaded []skills.Skill
	blobs := map[string]string{}
	for _, ref := range list {
		sk, err := s.SkillArchive(ctx, ref.Digest)
		if err != nil {
			return nil, nil, fmt.Errorf("controller: skill %s: %w", ref.Name, err)
		}
		if sk.Name != ref.Name || sk.Digest != ref.Digest {
			return nil, nil, fmt.Errorf("%w: the skill stored as %s is %s at %s, not %s", ErrInputs, short(ref.Digest), sk.Name, short(sk.Digest), ref.Name)
		}
		ids, err := sk.FileBlobs()
		if err != nil {
			return nil, nil, fmt.Errorf("controller: skill %s: %w", ref.Name, err)
		}
		for _, id := range ids {
			if id != emptyBlob {
				blobs[id] = sk.Name
			}
		}
		loaded = append(loaded, sk)
	}
	return loaded, blobs, nil
}

var fullObjectID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// skillCopies returns the paths that commit adds or modifies, compared with
// base, whose content is identical to a file of one of the builder's skills.
// blobs maps the Git blob ID of every skill file to its skill's name.
func skillCopies(ctx context.Context, store, base, commit string, blobs map[string]string) ([]string, error) {
	if len(blobs) == 0 {
		return nil, nil
	}
	if !fullObjectID.MatchString(base) || !fullObjectID.MatchString(commit) {
		return nil, errors.New("controller: base and commit must be full commit IDs")
	}
	out, err := gitimport.Plumbing(store, "")(ctx, nil, "diff-tree", "--no-commit-id", "--no-renames", "-r", "-z", base, commit)
	if err != nil {
		return nil, fmt.Errorf("controller: list changed files: %w", err)
	}
	// Each entry is ":<old mode> <new mode> <old blob> <new blob> <status>"
	// and then the path, each ended by a NUL.
	fields := strings.Split(out, "\x00")
	var copied []string
	for i := 0; i+1 < len(fields); i += 2 {
		meta, path := strings.Fields(strings.TrimPrefix(fields[i], ":")), fields[i+1]
		if len(meta) != 5 {
			return nil, fmt.Errorf("controller: unexpected diff-tree entry %q", fields[i])
		}
		if status := meta[4]; status != "A" && status != "M" {
			continue
		}
		if _, ok := blobs[meta[3]]; ok {
			copied = append(copied, path)
		}
	}
	return copied, nil
}
