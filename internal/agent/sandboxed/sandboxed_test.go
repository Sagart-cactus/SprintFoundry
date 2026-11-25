package sandboxed

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sagart-cactus/sprintfoundry/internal/agent"
	"github.com/sagart-cactus/sprintfoundry/internal/container"
	"github.com/sagart-cactus/sprintfoundry/internal/demo"
	"github.com/sagart-cactus/sprintfoundry/internal/gitimport"
	"github.com/sagart-cactus/sprintfoundry/internal/sandbox"
	"github.com/sagart-cactus/sprintfoundry/internal/sandbox/containerbox"
	"github.com/sagart-cactus/sprintfoundry/internal/skills"
)

const gitImage = "docker.io/alpine/git@sha256:29cff25811f790b9f72fc266bf8009a5a911714c0e03c31c47339c50909d9aef"

func TestTaskTextCarriesCriteriaAndFeedbackOnly(t *testing.T) {
	first := TaskText(agent.Task{Criteria: string(demo.Criteria())})
	if !strings.Contains(first, "export-owner-only") || strings.Contains(first, "previous attempt") {
		t.Errorf("first round task:\n%s", first)
	}
	second := TaskText(agent.Task{Criteria: string(demo.Criteria()),
		Feedback: []agent.Feedback{{Criterion: "export-owner-only", Symptom: "a request that should be refused was allowed"}}})
	if !strings.Contains(second, "- export-owner-only: a request that should be refused was allowed") {
		t.Errorf("second round task lacks the feedback:\n%s", second)
	}
	for _, secret := range []string{"export-denied", "/invoices/export.csv", "403", "member-session", "checks.yaml"} {
		if strings.Contains(first+second, secret) {
			t.Errorf("the task mentions %q", secret)
		}
	}
}

func TestCodexScript(t *testing.T) {
	script, err := Codex("http://sf-run-abc-proxy:8080/v1", "gpt-5")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"codex exec --json", "--dangerously-bypass-approvals-and-sandbox", "--cd /workspace/repo",
		`base_url = "http://sf-run-abc-proxy:8080/v1"`, `wire_api = "responses"`, `web_search="disabled"`, "- < /sf/task.md"} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q:\n%s", want, script)
		}
	}
	// The builder's script is pinned byte for byte: CodexIn must not change it.
	const builderScript = `mkdir -p "${CODEX_HOME:-$HOME/.codex}" && codex exec --json --skip-git-repo-check --ephemeral ` +
		`--dangerously-bypass-approvals-and-sandbox --cd /workspace/repo -m gpt-5 ` +
		`-c 'model_providers.sf={ name = "sprintfoundry proxy", base_url = "http://sf-run-abc-proxy:8080/v1", wire_api = "responses" }' ` +
		`-c 'model_provider="sf"' -c 'check_for_update_on_startup=false' -c 'analytics.enabled=false' ` +
		`-c 'web_search="disabled"' - < /sf/task.md`
	if script != builderScript {
		t.Errorf("the builder's script changed:\n got %q\nwant %q", script, builderScript)
	}
	reviewer, err := CodexIn("/workspace", "http://sf-run-abc-proxy:8080/v1", "gpt-5")
	if err != nil || reviewer != strings.Replace(builderScript, "--cd /workspace/repo ", "--cd /workspace ", 1) {
		t.Errorf("CodexIn(/workspace) = %q, %v", reviewer, err)
	}
	for _, dir := range []string{"", "workspace", "/workspace/", "/work space", "/workspace;rm -rf /", "/workspace/../etc", "/a//b", "/$HOME"} {
		if _, err := CodexIn(dir, "http://sf-run-abc-proxy:8080/v1", "gpt-5"); err == nil {
			t.Errorf("CodexIn(%q) was accepted", dir)
		}
	}
	if _, err := Codex("http://sf-run-abc-proxy:8080/v1", "qwen2.5-coder:7b"); err != nil {
		t.Errorf("a local model name was refused: %v", err)
	}
	for _, bad := range [][2]string{
		{"http://sf-proxy:8080/v1", "qwen:7b; rm -rf /"},
		{"http://sf-proxy:8080/v1", "-c evil"},
		{"http://evil.example/v1; rm -rf /", "gpt-5"},
		{"http://sf-proxy:8080/v1", "gpt-5'; curl evil.example #"},
		{"https://api.openai.com/v1", "gpt-5"},
	} {
		if _, err := Codex(bad[0], bad[1]); err == nil {
			t.Errorf("Codex(%q, %q) was accepted", bad[0], bad[1])
		}
	}
}

type world struct {
	t      *testing.T
	ctx    context.Context
	store  string
	parent string
	agent  *Agent
}

func newWorld(t *testing.T, script string) *world {
	t.Helper()
	cli := container.CLI{}
	probe, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := cli.Available(probe); err != nil {
		if os.Getenv("CI") != "" && os.Getenv("SPRINTFOUNDRY_NO_CONTAINERS") == "" {
			t.Fatalf("no container runtime in CI, and this test must not be skipped silently: %v", err)
		}
		t.Skipf("no container runtime: %v", err)
	}
	ctx, cancelAll := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancelAll)
	if err := cli.Pull(ctx, gitImage); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(t.TempDir(), "store.git")
	parent, err := demo.SeedStore(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	return &world{t: t, ctx: ctx, store: store, parent: parent, agent: &Agent{
		Label:   "stub agent",
		Sandbox: &containerbox.Backend{CLI: cli},
		Spec:    sandbox.Spec{Image: gitImage, Network: sandbox.NetworkNone, Env: map[string]string{"HOME": "/home/agent"}},
		Guard:   sandbox.Guard{WorkspaceRoot: t.TempDir(), AllowedEnv: []string{"HOME"}, NoSecrets: true},
		Store:   store, Parent: parent, Script: script,
	}}
}

// importChange does what the controller does with a builder's change.
func (w *world) importChange(c agent.Change) (gitimport.Result, error) {
	return gitimport.Import(w.ctx, gitimport.Request{Store: w.store, Parent: w.parent, TestedTree: c.TestedTree,
		Patch: c.Patch, Message: "change\n", AuthorName: "b", AuthorEmail: "b@sprintfoundry.invalid"})
}

func TestAgentRoundsBuildOnEachOtherAndImportCleanly(t *testing.T) {
	// Round 1 adds a line. Round 2 checks that round 1 is already applied and
	// that it was told the feedback, then adds another line.
	script := `set -e
if grep -q "previous attempt" /sf/task.md; then
  grep -q "^ROUND = 1$" app.py
  grep -q "export-owner-only: a request that should be refused was allowed" /sf/task.md
  echo "ROUND = 2" >> app.py
else
  echo "ROUND = 1" >> app.py
fi
test ! -e /sf/checks.yaml
echo done`
	w := newWorld(t, script)

	first, err := w.agent.Run(w.ctx, nil, "", agent.Task{Criteria: string(demo.Criteria())})
	if err != nil {
		t.Fatalf("round 1: %v", err)
	}
	if _, err := w.importChange(first); err != nil {
		t.Fatalf("round 1 did not import: %v", err)
	}

	second, err := w.agent.Run(w.ctx, nil, "", agent.Task{Criteria: string(demo.Criteria()),
		Feedback: []agent.Feedback{{Criterion: "export-owner-only", Symptom: "a request that should be refused was allowed"}}})
	if err != nil {
		t.Fatalf("round 2: %v", err)
	}
	imported, err := w.importChange(second)
	if err != nil {
		t.Fatalf("round 2 did not import: %v", err)
	}
	content, err := gitimport.ReadFile(w.ctx, w.store, imported.Commit, "app.py")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "ROUND = 1\nROUND = 2\n") {
		t.Errorf("round 2 does not contain both rounds:\n%s", content[len(content)-60:])
	}
	if !strings.Contains(second.Summary, "done") {
		t.Errorf("summary = %q", second.Summary)
	}
}

func TestAgentThatChangesNothingOrExitsBadly(t *testing.T) {
	w := newWorld(t, "true")
	if _, err := w.agent.Run(w.ctx, nil, "", agent.Task{Criteria: "x"}); !errors.Is(err, ErrNoChange) {
		t.Fatalf("no change: err = %v, want ErrNoChange", err)
	}
	w.agent.Script = "echo partial >> app.py; echo boom >&2; exit 3"
	if _, err := w.agent.Run(w.ctx, nil, "", agent.Task{Criteria: "x"}); err == nil || !strings.Contains(err.Error(), "exited with 3") {
		t.Fatalf("failing agent: err = %v", err)
	}
}

func TestASymlinkFromTheAgentIsRefusedOnImport(t *testing.T) {
	w := newWorld(t, "ln -s /etc/passwd Dockerfile.link")
	change, err := w.agent.Run(w.ctx, nil, "", agent.Task{Criteria: "x"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := w.importChange(change); !errors.Is(err, gitimport.ErrForbiddenEntry) {
		t.Fatalf("import of a symbolic link: err = %v, want ErrForbiddenEntry", err)
	}
}

func TestAgentRefusesAnUnsafeSpec(t *testing.T) {
	a := &Agent{Sandbox: &containerbox.Backend{CLI: container.CLI{Bin: "definitely-not-a-runtime"}},
		Spec:  sandbox.Spec{Image: "alpine:latest", Network: sandbox.NetworkNone},
		Guard: sandbox.Guard{WorkspaceRoot: t.TempDir(), NoSecrets: true}, Parent: strings.Repeat("a", 40)}
	if _, err := a.Run(context.Background(), nil, "", agent.Task{}); !errors.Is(err, sandbox.ErrUnsafeSpec) {
		t.Fatalf("err = %v, want ErrUnsafeSpec", err)
	}
}

func TestAgentSeesNoHistoryAndCannotFloodTheController(t *testing.T) {
	w := newWorld(t, `set -e
test "$(git rev-list --count HEAD)" = 1
test "$(git log -1 --format=%s)" = base
printf '\033]52;c;ZXZpbA==\007\033[2Kfake: Result: passed\n'
head -c 5000000 /dev/zero | tr '\0' 'x'
echo "X = 1" >> app.py`)
	var logged []string
	w.agent.Log = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	change, err := w.agent.Run(w.ctx, nil, "", agent.Task{Criteria: "x"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := w.importChange(change); err != nil {
		t.Fatalf("a change against the history-free base did not import onto the parent: %v", err)
	}
	if len(change.Summary) > 3000 {
		t.Errorf("the summary kept %d bytes of output", len(change.Summary))
	}
	all := strings.Join(logged, "\n") + change.Summary
	if strings.ContainsAny(all, "\x1b\x07") {
		t.Error("terminal control characters from the agent reached the person's screen")
	}
}

// The builder describes its change outside the repository: the description
// comes back with the change and is never part of the patch.
func TestTheBuilderDescribesItsChangeOutsideThePatch(t *testing.T) {
	script := `set -e
grep -q "` + DescriptionPath + `" /sf/task.md
echo "ROUND = 1" >> app.py
printf '# Count the rounds\r\n\r\nAdds a round counter to app.py.\n\nNothing else changes.\n' > ` + DescriptionPath
	w := newWorld(t, script)
	c, err := w.agent.Run(w.ctx, nil, "", agent.Task{Criteria: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Title != "Count the rounds" || c.Body != "Adds a round counter to app.py.\n\nNothing else changes." {
		t.Errorf("title %q, body %q", c.Title, c.Body)
	}
	if strings.Contains(string(c.Patch), "pull-request.md") || strings.Contains(string(c.Patch), "Count the rounds") {
		t.Errorf("the description is in the patch:\n%s", c.Patch)
	}

	// No description, a symlink to one, a FIFO and a directory all give an
	// empty description and keep the change.
	for name, script := range map[string]string{
		"none":      `echo x >> app.py`,
		"symlink":   `echo x >> app.py; printf 'Title\n' > /workspace/real.md; ln -s /workspace/real.md ` + DescriptionPath,
		"fifo":      `echo x >> app.py; mkfifo ` + DescriptionPath,
		"directory": `echo x >> app.py; mkdir ` + DescriptionPath,
	} {
		w.agent.Script = script
		c, err := w.agent.Run(w.ctx, nil, "", agent.Task{Criteria: "x"})
		if err != nil || len(c.Patch) == 0 {
			t.Errorf("%s: %v", name, err)
		}
		if c.Title != "" || c.Body != "" {
			t.Errorf("%s: title %q, body %q", name, c.Title, c.Body)
		}
	}

	// A description larger than the limit is cut, not refused.
	w.agent.Script = `echo x >> app.py; { echo Big; echo; head -c 200000 /dev/zero | tr '\0' a; } > ` + DescriptionPath
	c, err = w.agent.Run(w.ctx, nil, "", agent.Task{Criteria: "x"})
	if err != nil || c.Title != "Big" || len(c.Body) == 0 || len(c.Body) > MaxDescriptionBytes {
		t.Errorf("large description: title %q, body %d bytes, %v", c.Title, len(c.Body), err)
	}
}

func TestParseDescription(t *testing.T) {
	for raw, want := range map[string][2]string{
		"":                           {"", ""},
		"\n\n  ## Title  \n\nBody\n": {"Title", "Body"},
		"Title only":                 {"Title only", ""},
		"T\nline1\n\nline2\n\n":      {"T", "line1\n\nline2"},
		"T\r\n\r\nB\r\n":             {"T", "B"},
	} {
		title, body := ParseDescription([]byte(raw))
		if title != want[0] || body != want[1] {
			t.Errorf("ParseDescription(%q) = %q, %q; want %q, %q", raw, title, body, want[0], want[1])
		}
	}
}

// A role's skills sit in the sandbox's home, where the agent finds them, and
// never in the checkout, so they never become part of the patch.
func TestSkillsAreInTheHomeAndNeverInThePatch(t *testing.T) {
	const marker = "SKILL-BODY-MARKER-4711"
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "demo", "ref"), 0o755); err != nil {
		t.Fatal(err)
	}
	text := "---\nname: demo\ndescription: A demo skill.\n---\n" + marker + "\n"
	for name, body := range map[string]string{"SKILL.md": text, "ref/notes.md": "notes\n"} {
		if err := os.WriteFile(filepath.Join(dir, "demo", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sk, err := skills.Load(filepath.Join(dir, "demo"))
	if err != nil {
		t.Fatal(err)
	}
	script := `set -e
for root in .agents .codex; do
  test -f /home/agent/$root/skills/demo/SKILL.md
  test -f /home/agent/$root/skills/demo/ref/notes.md
  grep -q ` + marker + ` /home/agent/$root/skills/demo/SKILL.md
done
! test -e .agents && ! test -e .codex
echo "ROUND = 1" >> app.py`
	w := newWorld(t, script)
	w.agent.Skills = []skills.Skill{sk}
	c, err := w.agent.Run(w.ctx, nil, "", agent.Task{Criteria: "x"})
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{".agents", ".codex", "SKILL.md", marker, "notes.md"} {
		if strings.Contains(string(c.Patch), leak) {
			t.Errorf("the patch mentions %q:\n%s", leak, c.Patch)
		}
	}
}

func TestSkillsTarShapeAndRefusals(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "demo", "ref"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "demo", "SKILL.md"), []byte("---\nname: demo\ndescription: d.\n---\nx\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "demo", "ref", "run.sh"), []byte("echo\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sk, err := skills.Load(filepath.Join(dir, "demo"))
	if err != nil {
		t.Fatal(err)
	}
	buf, err := SkillsTar([]skills.Skill{sk})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	tr := tar.NewReader(buf)
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		if h.Typeflag == tar.TypeDir && h.Mode != 0o755 {
			t.Errorf("directory %s has mode %o", h.Name, h.Mode)
		}
		if h.Uid != 0 || h.Gid != 0 {
			t.Errorf("%s has owner %d:%d", h.Name, h.Uid, h.Gid)
		}
		got[h.Name] = h.Mode
	}
	for _, root := range []string{".agents", ".codex"} {
		for _, d := range []string{root + "/", root + "/skills/", root + "/skills/demo/", root + "/skills/demo/ref/"} {
			if m, ok := got[d]; !ok || m != 0o755 {
				t.Errorf("directory %s: present %v, mode %o", d, ok, m)
			}
		}
		if got[root+"/skills/demo/SKILL.md"] != 0o644 || got[root+"/skills/demo/ref/run.sh"] != 0o755 {
			t.Errorf("file modes under %s: %v", root, got)
		}
	}

	// An entry that escapes the skill folder, or is not a file or a
	// directory, is refused.
	for name, hdr := range map[string]tar.Header{
		"escape":  {Name: "demo/../../evil", Typeflag: tar.TypeReg, Mode: 0o644},
		"symlink": {Name: "demo/x", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		"outside": {Name: "other/x", Typeflag: tar.TypeReg, Mode: 0o644},
	} {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		_ = tw.WriteHeader(&hdr)
		_ = tw.Close()
		if _, err := SkillsTar([]skills.Skill{{Name: "demo", Archive: b.Bytes()}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
