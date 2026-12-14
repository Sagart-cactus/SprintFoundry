package reviewer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sagart-cactus/sprintfoundry/internal/checks"
	"github.com/sagart-cactus/sprintfoundry/internal/container"
	"github.com/sagart-cactus/sprintfoundry/internal/runnerimage"
	"github.com/sagart-cactus/sprintfoundry/internal/runspec"
	"github.com/sagart-cactus/sprintfoundry/internal/sandbox"
	"github.com/sagart-cactus/sprintfoundry/internal/sandbox/containerbox"
	"github.com/sagart-cactus/sprintfoundry/internal/skills"
)

const (
	// A small image with git and busybox tools, standing in for the agent image.
	gitImage    = "docker.io/alpine/git@sha256:29cff25811f790b9f72fc266bf8009a5a911714c0e03c31c47339c50909d9aef"
	pythonImage = "docker.io/library/python:3.13-alpine@sha256:9ef1a599f863231c3d91e941389bfdc4a2d6070557243d54df1a4e57015b960e"
	fakeKey     = "sk-fake-for-tests-only"
)

func sampleTask() Task {
	return Task{
		IssueText: "Owners can download their invoices as a CSV file. Members cannot.",
		Actors: map[string]map[string]string{
			"owner":  {"X-User": "owner-1", "X-Role": "owner"},
			"member": {"X-User": "member-1"},
		},
		PreviewURL: "http://sf-r1-abc-preview:8000",
	}
}

// fencedYAML returns the first ```yaml block of text.
func fencedYAML(t *testing.T, text string) string {
	t.Helper()
	_, rest, ok := strings.Cut(text, "```yaml\n")
	if !ok {
		t.Fatalf("no yaml example in:\n%s", text)
	}
	body, _, ok := strings.Cut(rest, "```")
	if !ok {
		t.Fatalf("the yaml example is not closed")
	}
	return body
}

func TestTaskTextHasTheFormatAndNoCode(t *testing.T) {
	task := sampleTask()
	text := TaskText(task)
	for i := 0; i < 5; i++ {
		if again := TaskText(task); again != text {
			t.Fatal("TaskText is not deterministic")
		}
	}
	for _, want := range []string{
		task.IssueText, task.PreviewURL,
		"- member\n", "  - X-User: member-1\n", "- owner\n", "  - X-Role: owner\n", "  - X-User: owner-1\n",
		// the check format of design 0003
		"version: 1", "actors:", "criterion:", "http:", "browser:", "request:", "open:", "expect:",
		"status", "header", "content-type", "body_contains", "body_not_contains", "json",
		"visible", "hidden", "text_visible", "url_matches",
		"baseline: fails", "baseline: passes", "holdout: true",
		// the rules
		"no code", "PREVIEW_URL", "curl", "holdout", "routes", "statuses", "content types",
		// the output
		"/workspace/checks.yaml", "/workspace/interface.md", "/workspace/rationale.md",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the task lacks %q", want)
		}
	}
	for _, never := range []string{"/workspace/repo", "repo.bundle", fakeKey, "Your earlier draft", "What the person asks"} {
		if strings.Contains(text, never) {
			t.Errorf("the task mentions %q", never)
		}
	}
	// The members are listed in order, so the text does not depend on map order.
	if strings.Index(text, "- member\n") > strings.Index(text, "- owner\n") {
		t.Error("actors are not in name order")
	}

	// The example is a valid draft with one check of each kind, every one
	// with a baseline.
	suite, baselines, err := checks.ParseDraft([]byte(fencedYAML(t, text)))
	if err != nil {
		t.Fatalf("the format example does not parse: %v", err)
	}
	kinds := map[string]bool{}
	for _, c := range suite.Checks {
		if c.HTTP != nil {
			kinds["http"] = true
		}
		if c.Browser != nil {
			kinds["browser"] = true
		}
		if baselines[c.ID] == "" {
			t.Errorf("example check %s has no baseline", c.ID)
		}
	}
	if !kinds["http"] || !kinds["browser"] {
		t.Errorf("the example lacks a kind: %v", kinds)
	}
}

func TestTaskTextCarriesTheEarlierDraftAndNote(t *testing.T) {
	task := sampleTask()
	earlier := Draft{
		// A fence inside the earlier draft must not end its block early.
		Suite:     []byte("version: 1\nactors: [owner]\nchecks: []\n# ```\n"),
		Interface: "The export is served at `GET /invoices/export.csv`.",
		Rationale: "Checked the invoices page.",
	}
	task.PreviousDraft = &earlier
	task.Note = "Also check that members are refused."
	text := TaskText(task)
	for _, want := range []string{string(earlier.Suite), earlier.Interface, earlier.Rationale, task.Note, task.IssueText, "````"} {
		if !strings.Contains(text, want) {
			t.Errorf("the task lacks %q:\n%s", want, text)
		}
	}
	// The earlier draft comes after the format reference, so the first yaml
	// block is still the example.
	if _, _, err := checks.ParseDraft([]byte(fencedYAML(t, text))); err != nil {
		t.Errorf("first yaml block: %v", err)
	}
	// Without a note, the earlier draft is still given.
	task.Note = ""
	if text := TaskText(task); !strings.Contains(text, earlier.Interface) {
		t.Error("the earlier draft is missing without a note")
	}
}

func TestValidateRefusesAnUnknownActor(t *testing.T) {
	spec := runspec.Spec{Actors: map[string]runspec.Actor{
		"owner":  {Headers: map[string]string{"X-User": "owner-1"}},
		"member": {Headers: map[string]string{"X-User": "member-1"}},
	}}
	draft := func(actor, request string) string {
		return "version: 1\nactors: [owner, " + actor + "]\nchecks:\n" +
			"  - id: c1\n    criterion: export\n    baseline: fails\n    http:\n      as: " + actor +
			"\n      request: " + request + "\n      expect:\n        status: 200\n"
	}
	known, _, err := checks.ParseDraft([]byte(draft("member", "GET /invoices/export.csv")))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(known, spec); err != nil {
		t.Errorf("a draft with known actors: %v", err)
	}
	unknown, _, err := checks.ParseDraft([]byte(draft("admin", "GET /invoices/export.csv")))
	if err != nil {
		t.Fatal(err)
	}
	err = Validate(unknown, spec)
	if err == nil || !strings.Contains(err.Error(), `"admin"`) || !strings.Contains(err.Error(), "member, owner") {
		t.Errorf("unknown actor: err = %v", err)
	}

	// A path that is not on the preview is refused when the draft is parsed.
	for _, request := range []string{"GET http://evil.example/", "GET //evil.example/x", "GET /a b"} {
		if _, _, err := checks.ParseDraft([]byte(draft("member", request))); !errors.Is(err, checks.ErrInvalidSuite) {
			t.Errorf("request %q: err = %v", request, err)
		}
	}
	browser := "version: 1\nactors: [owner]\nchecks:\n  - id: b1\n    criterion: export\n    baseline: fails\n" +
		"    browser:\n      as: owner\n      open: //evil.example/\n      expect:\n        text_visible: x\n"
	if _, _, err := checks.ParseDraft([]byte(browser)); !errors.Is(err, checks.ErrInvalidSuite) {
		t.Errorf("browser open on another host: err = %v", err)
	}
}

func TestDraftRefusesAnUnsafeSpecOrPreviewURL(t *testing.T) {
	a := &Agent{Sandbox: &containerbox.Backend{CLI: container.CLI{Bin: "definitely-not-a-runtime"}},
		Spec:  sandbox.Spec{Image: gitImage, Network: sandbox.NetworkProxyOnly, Env: map[string]string{"HOME": "/home/agent"}},
		Guard: sandbox.Guard{WorkspaceRoot: t.TempDir(), AllowedEnv: []string{"HOME"}, NoSecrets: true}}
	// The guard must allow PREVIEW_URL: the agent does not widen it.
	if _, err := a.Draft(context.Background(), sampleTask()); !errors.Is(err, sandbox.ErrUnsafeSpec) {
		t.Errorf("guard without PREVIEW_URL: err = %v, want ErrUnsafeSpec", err)
	}
	a.Guard.AllowedEnv = append(a.Guard.AllowedEnv, "PREVIEW_URL")
	for _, url := range []string{"", "https://example.com", "http://preview:8000/x", "http://preview:8000\nX=1", "http://a b:80", "file:///etc"} {
		task := sampleTask()
		task.PreviewURL = url
		if _, err := a.Draft(context.Background(), task); err == nil || !strings.Contains(err.Error(), "preview URL") {
			t.Errorf("preview URL %q: err = %v", url, err)
		}
	}
}

// recorder is a sandbox that records every call and does nothing.
type recorder struct{ calls []string }

func (r *recorder) Create(context.Context, sandbox.Validated) (string, error) {
	r.calls = append(r.calls, "Create")
	return "sf-sbx-fake", nil
}
func (r *recorder) Exec(context.Context, string, sandbox.Command) (sandbox.Result, error) {
	r.calls = append(r.calls, "Exec")
	return sandbox.Result{}, nil
}
func (r *recorder) CopyIn(context.Context, string, string, io.Reader) error {
	r.calls = append(r.calls, "CopyIn")
	return nil
}
func (r *recorder) CopyOut(context.Context, string, string) (io.ReadCloser, error) {
	r.calls = append(r.calls, "CopyOut")
	return io.NopCloser(strings.NewReader("")), nil
}
func (r *recorder) Destroy(context.Context, string) error {
	r.calls = append(r.calls, "Destroy")
	return nil
}

// The reviewer reaches nothing but the proxy and the preview: any other
// network is refused before the sandbox is touched.
func TestDraftRefusesANetworkThatIsNotProxyOnly(t *testing.T) {
	for _, network := range []sandbox.Network{sandbox.NetworkNone, "", "host", "bridge"} {
		rec := &recorder{}
		a := &Agent{Sandbox: rec, Script: "true",
			Spec:  sandbox.Spec{Image: gitImage, Network: network, Env: map[string]string{"HOME": "/home/agent"}},
			Guard: sandbox.Guard{WorkspaceRoot: t.TempDir(), AllowedEnv: []string{"HOME", "PREVIEW_URL"}, NoSecrets: true}}
		_, err := a.Draft(context.Background(), sampleTask())
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", network)) {
			t.Errorf("network %q: err = %v, want one naming the network", network, err)
		}
		if len(rec.calls) != 0 {
			t.Errorf("network %q: the sandbox was called: %v", network, rec.calls)
		}
	}
}

func runtimeOrSkip(t *testing.T) container.CLI {
	t.Helper()
	cli := container.CLI{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := cli.Available(ctx); err != nil {
		if os.Getenv("CI") != "" && os.Getenv("SPRINTFOUNDRY_NO_CONTAINERS") == "" {
			t.Fatalf("no container runtime in CI, and this test must not be skipped silently: %v", err)
		}
		t.Skipf("no container runtime: %v", err)
	}
	if _, err := runnerimage.ProgramBinary(runnerimage.Proxy, cli.Arch(ctx)); errors.Is(err, runnerimage.ErrNotEmbedded) {
		t.Skip(err.Error())
	}
	return cli
}

// previewServer stands in for the unchanged application.
const previewServer = `
import http.server
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        ok = self.path == "/invoices"
        body = b"INV-0001" if ok else b"not found"
        self.send_response(200 if ok else 404); self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)
    def log_message(self, *a): pass
http.server.HTTPServer(("0.0.0.0", 8000), H).serve_forever()
`

const draftedSuite = `version: 1
actors: [owner]
checks:
  - id: export-owner
    criterion: export-csv
    baseline: fails
    http:
      as: owner
      request: GET /invoices/export.csv
      expect:
        status: 200
`

// The reviewer reaches the model proxy and the preview, and nothing else. It
// has no code, and hands back what it wrote.
func TestTheReviewerDraftsAgainstThePreview(t *testing.T) {
	cli := runtimeOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	for _, image := range []string{gitImage, pythonImage} {
		if err := cli.Pull(ctx, image); err != nil {
			t.Fatalf("pull %s: %v", image, err)
		}
	}
	proxyImage, err := runnerimage.BuildProgram(ctx, cli, runnerimage.Proxy, nil)
	if err != nil {
		t.Fatal(err)
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000)
	labels := map[string]string{"sprintfoundry.test": suffix}
	net, err := containerbox.StartNetwork(ctx, cli, "t"+suffix, containerbox.ProxyConfig{
		Image: proxyImage, Preset: "openai-responses", Upstream: "http://sf-test-nowhere:9000",
		Key: fakeKey, MaxRequests: 1, TempDir: t.TempDir(),
	}, labels)
	if err != nil {
		t.Fatalf("StartNetwork: %v", err)
	}
	// The preview runs on its own internal network, as evaluation runs it,
	// beside a decoy the reviewer must not reach.
	previewNet := "sf-test-previewnet-" + suffix
	preview, decoy := "sf-test-preview-"+suffix, "sf-test-decoy-"+suffix
	t.Cleanup(func() {
		bg := context.Background()
		_ = cli.Remove(bg, preview, decoy)
		net.Close(bg)
		_ = cli.NetworkRemove(bg, previewNet)
	})
	if err := cli.NetworkCreate(ctx, previewNet, true, labels); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{preview, decoy} {
		if _, err := cli.Run(ctx, container.RunOptions{Name: name, Image: pythonImage, Network: previewNet, Labels: labels,
			Entrypoint: "python", Args: []string{"-c", previewServer}}); err != nil {
			t.Fatalf("start %s: %v", name, err)
		}
	}
	if err := net.Attach(ctx, preview); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	decoyIP, err := cli.IPAddress(ctx, decoy, previewNet)
	if err != nil {
		t.Fatalf("decoy address: %v", err)
	}
	// Control: the decoy does answer, from its own network.
	control := "import urllib.request,time\nfor i in range(40):\n  try:\n    urllib.request.urlopen('http://" + decoyIP +
		":8000/invoices',timeout=3); break\n  except Exception: time.sleep(0.5)\nelse: raise SystemExit(1)"
	if r, _ := cli.Exec(ctx, preview, nil, "python", "-c", control); r.ExitCode != 0 {
		t.Fatalf("control failed: the decoy does not answer at %s: %s", decoyIP, r.Stderr)
	}

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "review-demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "review-demo", "SKILL.md"),
		[]byte("---\nname: review-demo\ndescription: A demo review skill.\n---\nLook at the preview.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sk, err := skills.Load(filepath.Join(dir, "review-demo"))
	if err != nil {
		t.Fatal(err)
	}

	script := `set -e
test "$(pwd)" = /workspace
test ! -e /workspace/repo
test "$(ls -A /sf)" = task.md
grep -qF "$PREVIEW_URL" /sf/task.md
test -f /home/agent/.codex/skills/review-demo/SKILL.md
body=""
for i in $(seq 1 40); do
  body=$(wget -q -T 3 -O - "$PREVIEW_URL/invoices") && break
  sleep 0.5
done
test "$body" = INV-0001
for target in http://1.1.1.1/ http://example.com/ http://` + decoy + `:8000/invoices http://` + decoyIP + `:8000/invoices; do
  if wget -q -T 3 -O - "$target" >/dev/null 2>&1; then echo "reached $target" >&2; exit 7; fi
done
cat > /workspace/checks.yaml <<'YAML'
` + draftedSuite + `YAML
printf 'The export is served at GET /invoices/export.csv as text/csv.\n' > /workspace/interface.md
printf 'The preview lists %s at /invoices.\n' "$body" > /workspace/rationale.md
echo drafted`

	a := &Agent{
		Label:   "stub reviewer",
		Sandbox: &containerbox.Backend{CLI: cli, Network: net.Internal, Labels: labels},
		Spec:    sandbox.Spec{Image: gitImage, Network: sandbox.NetworkProxyOnly, Env: map[string]string{"HOME": "/home/agent"}},
		Guard:   sandbox.Guard{WorkspaceRoot: t.TempDir(), AllowedEnv: []string{"HOME", "PREVIEW_URL"}, Secrets: []string{fakeKey}},
		Script:  script,
		Skills:  []skills.Skill{sk},
	}
	var logged []string
	a.Log = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	task := sampleTask()
	task.PreviewURL = "http://" + preview + ":8000"
	d, err := a.Draft(ctx, task)
	if err != nil {
		t.Fatalf("Draft: %v", err)
	}
	if string(d.Suite) != draftedSuite {
		t.Errorf("suite = %q", d.Suite)
	}
	if d.Interface != "The export is served at GET /invoices/export.csv as text/csv.\n" {
		t.Errorf("interface = %q", d.Interface)
	}
	if d.Rationale != "The preview lists INV-0001 at /invoices.\n" {
		t.Errorf("rationale = %q", d.Rationale)
	}
	if !strings.Contains(strings.Join(logged, "\n"), "drafted") {
		t.Errorf("log = %q", logged)
	}

	// Only checks.yaml is required. It must be a regular file within its
	// bound. The notes and the rationale must be within theirs; like the
	// builder's description, one that is not a regular file counts as none.
	for name, c := range map[string]struct {
		script string
		errHas string
	}{
		"no suite":            {"true", "checks.yaml"},
		"suite is a symlink":  {"printf 'version: 1\\n' > /workspace/real.yaml; ln -s /workspace/real.yaml /workspace/checks.yaml", "checks.yaml"},
		"suite is a fifo":     {"mkfifo /workspace/checks.yaml", "checks.yaml"},
		"suite too large":     {"head -c 262145 /dev/zero | tr '\\0' a > /workspace/checks.yaml", "checks.yaml"},
		"notes too large":     {"echo v > /workspace/checks.yaml; head -c 65537 /dev/zero | tr '\\0' a > /workspace/interface.md", "interface.md"},
		"agent fails":         {"echo boom >&2; exit 3", "exited with 3"},
		"rationale too large": {"echo v > /workspace/checks.yaml; head -c 65537 /dev/zero | tr '\\0' a > /workspace/rationale.md", "rationale.md"},
		"suite only": {"head -c 262144 /dev/zero | tr '\\0' a > /workspace/checks.yaml; " +
			"echo n > /workspace/n; ln -s /workspace/n /workspace/interface.md; mkdir /workspace/rationale.md", ""},
	} {
		a.Script = c.script
		d, err := a.Draft(ctx, task)
		if c.errHas == "" {
			if err != nil || len(d.Suite) != 262144 || d.Interface != "" || d.Rationale != "" {
				t.Errorf("%s: %d bytes, %q, %q, %v", name, len(d.Suite), d.Interface, d.Rationale, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.errHas) {
			t.Errorf("%s: err = %v, want one naming %s", name, err, c.errHas)
		}
	}
}
