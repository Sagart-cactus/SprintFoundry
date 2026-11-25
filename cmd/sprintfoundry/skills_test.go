package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sagart-cactus/sprintfoundry/internal/skills"
	"github.com/sagart-cactus/sprintfoundry/internal/store/postgres"
	"github.com/sagart-cactus/sprintfoundry/internal/store/postgres/pgtest"
)

// useSkillStore points the skills command at a fresh test database and
// returns a store for looking at what the command did.
func useSkillStore(t *testing.T) *postgres.Store {
	t.Helper()
	ctx := context.Background()
	url := pgtest.FreshURL(t)
	old := openSkillStore
	openSkillStore = func(ctx context.Context, _ string) (*postgres.Store, error) { return postgres.Open(ctx, url) }
	t.Cleanup(func() { openSkillStore = old })
	store, err := postgres.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

func writeSkill(t *testing.T, dir, name, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	md := "---\nname: " + name + "\ndescription: Use when testing " + name + ".\n---\n" + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runSkills(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := skillsCommand(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestSkillsAddListRemove(t *testing.T) {
	store := useSkillStore(t)
	dir := writeSkill(t, filepath.Join(t.TempDir(), "go-style"), "go-style", "Prefer small functions.")
	other := writeSkill(t, filepath.Join(t.TempDir(), "review-tone"), "review-tone", "Be kind.")

	if code, _, errs := runSkills("add", "--role", "reviewer", "--from", dir); code != 0 {
		t.Fatalf("org add: %d %s", code, errs)
	}
	if code, _, errs := runSkills("add", "--role", "builder", "--repo", "Acme/Shop", "--from", other); code != 0 {
		t.Fatalf("repo add: %d %s", code, errs)
	}
	rows, err := store.RegisteredSkills(context.Background())
	if err != nil || len(rows) != 2 {
		t.Fatalf("registry: %v %v", rows, err)
	}
	if code, _, _ := runSkills("add", "--role", "reviewer", "--repo", "not a repo", "--from", dir); code != 2 {
		t.Errorf("bad repo exit = %d, want 2", code)
	}

	code, out, errs := runSkills("list")
	if code != 0 {
		t.Fatalf("list: %d %s", code, errs)
	}
	for _, want := range []string{"reviewer", "all repositories", "go-style", "builder", "acme/shop", "review-tone"} {
		if !strings.Contains(out, want) {
			t.Errorf("list output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "github.com/") || strings.Contains(out, "sha256:") {
		t.Errorf("list shows the storage form:\n%s", out)
	}

	if code, _, _ := runSkills("remove", "--role", "reviewer", "--repo", "acme/shop", "--name", "go-style"); code != 1 {
		t.Errorf("removing under the wrong scope exit = %d, want 1", code)
	}
	if code, _, errs := runSkills("remove", "--role", "reviewer", "--name", "go-style"); code != 0 {
		t.Fatalf("remove org: %d %s", code, errs)
	}
	if code, _, errs := runSkills("remove", "--role", "builder", "--repo", "acme/shop", "--name", "review-tone"); code != 0 {
		t.Fatalf("remove repo: %d %s", code, errs)
	}
	if rows, _ := store.RegisteredSkills(context.Background()); len(rows) != 0 {
		t.Errorf("registry after remove: %v", rows)
	}
}

func TestSkillsAddRefusesASkillHoldingAKey(t *testing.T) {
	store := useSkillStore(t)
	t.Setenv("LINEAR_API_KEY", "lin_api_x")
	dir := writeSkill(t, filepath.Join(t.TempDir(), "leaky"), "leaky", "Use the key lin_api_x to log in.")
	code, _, errs := runSkills("add", "--role", "reviewer", "--from", dir)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(errs, "LINEAR_API_KEY") || strings.Contains(errs, "lin_api_x") {
		t.Errorf("error should name the kind and never the value: %s", errs)
	}
	if rows, _ := store.RegisteredSkills(context.Background()); len(rows) != 0 {
		t.Errorf("a refused skill was stored: %v", rows)
	}
}

func TestSkillsAddWarnsForBuilderSkills(t *testing.T) {
	useSkillStore(t)
	dir := writeSkill(t, filepath.Join(t.TempDir(), "plain"), "plain", "Keep commits small.")
	const warning = "Builder skills are read by the builder. Do not put checks, expected values or secrets in them."
	_, out, _ := runSkills("add", "--role", "builder", "--from", dir)
	if !strings.Contains(out, warning) {
		t.Errorf("builder add did not warn:\n%s", out)
	}
	_, out, _ = runSkills("add", "--role", "reviewer", "--from", dir)
	if strings.Contains(out, warning) {
		t.Errorf("reviewer add warned:\n%s", out)
	}
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestSkillsAddFromGitPinsTheCommit(t *testing.T) {
	store := useSkillStore(t)
	repo := filepath.Join(t.TempDir(), "skills-repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "--quiet", "-b", "main")
	writeSkill(t, filepath.Join(repo, "skills", "tidy"), "tidy", "First text.")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "--quiet", "-m", "one")
	first := gitIn(t, repo, "rev-parse", "HEAD")
	writeSkill(t, filepath.Join(repo, "skills", "tidy"), "tidy", "Second text.")
	gitIn(t, repo, "commit", "--quiet", "-am", "two")

	if code, _, errs := runSkills("add", "--role", "reviewer", "--from", repo, "--path", "skills/tidy", "--commit", first); code != 0 {
		t.Fatalf("add from git: %d %s", code, errs)
	}
	rows, err := store.RegisteredSkills(context.Background())
	if err != nil || len(rows) != 1 || rows[0].Name != "tidy" {
		t.Fatalf("registry: %v %v", rows, err)
	}
	archive, err := store.GetInput(context.Background(), rows[0].Digest)
	if err != nil {
		t.Fatal(err)
	}
	sk, err := skills.FromArchive(archive)
	if err != nil {
		t.Fatal(err)
	}
	if has, _ := sk.Contains("First text."); !has {
		t.Error("the stored skill is not the first commit's")
	}
	if has, _ := sk.Contains("Second text."); has {
		t.Error("the stored skill holds the later commit's text")
	}

	// Wrong shapes of a Git source are refused before anything is fetched.
	for name, args := range map[string][]string{
		"short commit":  {"--from", repo, "--path", "skills/tidy", "--commit", first[:7]},
		"upper commit":  {"--from", repo, "--path", "skills/tidy", "--commit", strings.ToUpper(first)},
		"missing path":  {"--from", repo, "--commit", first},
		"dotdot path":   {"--from", repo, "--path", "../x", "--commit", first},
		"absolute path": {"--from", repo, "--path", "/skills/tidy", "--commit", first},
	} {
		if code, _, _ := runSkills(append([]string{"add", "--role", "reviewer"}, args...)...); code != 2 {
			t.Errorf("%s: exit = %d, want 2", name, code)
		}
	}
	// Any URL but a GitHub repository is refused.
	for _, u := range []string{"https://example.com/o/r", "http://github.com/o/r", "ssh://git@github.com/o/r", "https://github.com/o/r/tree/main", "file:///tmp/x"} {
		if code, _, errs := runSkills("add", "--role", "reviewer", "--from", u, "--path", "skills/tidy", "--commit", first); code != 1 || !strings.Contains(errs, "GitHub") {
			t.Errorf("%s: exit = %d, %s", u, code, errs)
		}
	}
}

func TestGitHubRepoFromURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/o/r": "o/r", "https://github.com/o/r.git": "o/r", "https://github.com/o/r.name": "o/r.name",
	} {
		if got, ok := githubRepoFromURL(raw); !ok || got != want {
			t.Errorf("%s = %q %v", raw, got, ok)
		}
	}
	for _, raw := range []string{"https://github.com/o", "https://user@github.com/o/r", "https://github.com/o/r?x=1", "https://github.com:444/o/r", "https://github.com/o/r/x"} {
		if _, ok := githubRepoFromURL(raw); ok {
			t.Errorf("%s was accepted", raw)
		}
	}
}
