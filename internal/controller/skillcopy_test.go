package controller

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sagart-cactus/sprintfoundry/internal/demo"
	"github.com/sagart-cactus/sprintfoundry/internal/skills"
	"github.com/sagart-cactus/sprintfoundry/internal/store/postgres"
)

// A change that adds or rewrites a file so it is identical to a file of one
// of the builder's skills is reported, whatever the file is called; a file
// the base already had, and the change leaves alone, is not.
func TestAChangeThatCopiesASkillFileGoesToAPerson(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	store := filepath.Join(t.TempDir(), "store.git")
	parent, err := demo.SeedStore(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(t.TempDir(), "index")
	git := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"--git-dir", store}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index, "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test", "GIT_CONFIG_GLOBAL="+os.DevNull)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// The skill holds a checklist, and a copy of the base's Dockerfile.
	dockerfile, err := exec.Command("git", "--git-dir", store, "cat-file", "blob", parent+":Dockerfile").Output()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, content := range map[string]string{
		"SKILL.md":           "---\nname: house-style\ndescription: How we write code here.\n---\n\nKeep it short.\n",
		"notes/checklist.md": "- name things plainly\n- no em dashes\n",
		"Dockerfile":         string(dockerfile),
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sk, err := skills.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := sk.FileBlobs()
	if err != nil {
		t.Fatal(err)
	}
	blobs := map[string]string{}
	for _, id := range ids {
		blobs[id] = sk.Name
	}
	if _, ok := blobs[git("", "rev-parse", parent+":Dockerfile")]; !ok {
		t.Fatal("test setup: the skill's Dockerfile is not the base's")
	}

	// The change adds the checklist under another name, rewrites app.py as
	// the skill's SKILL.md, adds a file of its own and leaves the Dockerfile.
	checklist := git("- name things plainly\n- no em dashes\n", "hash-object", "-w", "--stdin")
	skillMD := git("---\nname: house-style\ndescription: How we write code here.\n---\n\nKeep it short.\n", "hash-object", "-w", "--stdin")
	own := git("print('mine')\n", "hash-object", "-w", "--stdin")
	git("", "read-tree", parent)
	git("", "update-index", "--add", "--cacheinfo", "100644,"+checklist+",docs/CONTRIBUTING.md")
	git("", "update-index", "--add", "--cacheinfo", "100644,"+skillMD+",app.py")
	git("", "update-index", "--add", "--cacheinfo", "100644,"+own+",tools/own.py")
	commit := git("copy the skill\n", "commit-tree", git("", "write-tree"), "-p", parent)

	copied, err := skillCopies(ctx, store, parent, commit, blobs)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(copied)
	if want := []string{"app.py", "docs/CONTRIBUTING.md"}; !slices.Equal(copied, want) {
		t.Errorf("copied %q, want %q", copied, want)
	}

	// Without skills nothing is a copy.
	if copied, err := skillCopies(ctx, store, parent, commit, nil); err != nil || len(copied) != 0 {
		t.Errorf("without skills: copied %q, %v", copied, err)
	}
	// A change that deletes a file is not a copy either.
	git("", "read-tree", parent)
	git("0 "+strings.Repeat("0", 40)+"\tDockerfile\n", "update-index", "--index-info")
	removed := git("remove the Dockerfile\n", "commit-tree", git("", "write-tree"), "-p", parent)
	if diff := git("", "diff-tree", "--name-status", parent, removed); diff != "D\tDockerfile" {
		t.Fatalf("test setup: the deletion changes %q", diff)
	}
	if copied, err := skillCopies(ctx, store, parent, removed, blobs); err != nil || len(copied) != 0 {
		t.Errorf("a deletion: copied %q, %v", copied, err)
	}
}

// skillShelf is a store holding one frozen skill list.
type skillShelf struct {
	list   postgres.SkillList
	skills map[string]skills.Skill
}

func (s skillShelf) SkillList(context.Context, string) (postgres.SkillList, error) {
	return s.list, nil
}
func (s skillShelf) SkillArchive(_ context.Context, digest string) (skills.Skill, error) {
	return s.skills[digest], nil
}

// An empty file carries nothing from a skill: a change that adds one passes,
// while a copy of the skill's other file still goes to a person.
func TestAnEmptySkillFileIsNotACopy(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	dir := t.TempDir()
	note := "Run the linter before handing over.\n"
	for name, content := range map[string]string{
		"SKILL.md":                "---\nname: py-layout\ndescription: How packages are laid out.\n---\n\nEvery package has an __init__.py.\n",
		"template/__init__.py":    "",
		"template/notes/check.md": note,
	} {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sk, err := skills.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	shelf := skillShelf{list: postgres.SkillList{{Name: sk.Name, Digest: sk.Digest}}, skills: map[string]skills.Skill{sk.Digest: sk}}
	loaded, blobs, err := LoadSkills(ctx, shelf, "sha256:"+strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || len(blobs) != 2 {
		t.Fatalf("loaded %d skills and %d blobs, want 1 and 2 (SKILL.md and the note)", len(loaded), len(blobs))
	}
	if _, ok := blobs[emptyBlob]; ok {
		t.Fatal("the empty file is in the blob map")
	}

	store := filepath.Join(t.TempDir(), "store.git")
	parent, err := demo.SeedStore(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(t.TempDir(), "index")
	git := func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"--git-dir", store}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index, "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test", "GIT_CONFIG_GLOBAL="+os.DevNull)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commitAdding := func(path, content string) string {
		t.Helper()
		blob := git(content, "hash-object", "-w", "--stdin")
		git("", "read-tree", parent)
		git("", "update-index", "--add", "--cacheinfo", "100644,"+blob+","+path)
		return git("add "+path+"\n", "commit-tree", git("", "write-tree"), "-p", parent)
	}

	empty := commitAdding("invoices/__init__.py", "")
	if copied, err := skillCopies(ctx, store, parent, empty, blobs); err != nil || len(copied) != 0 {
		t.Errorf("an empty __init__.py: copied %q, %v", copied, err)
	}
	copyCommit := commitAdding("docs/check.md", note)
	if copied, err := skillCopies(ctx, store, parent, copyCommit, blobs); err != nil || !slices.Equal(copied, []string{"docs/check.md"}) {
		t.Errorf("a copy of the note: copied %q, %v", copied, err)
	}
}
