package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sagart-cactus/sprintfoundry/internal/agent/reviewer"
	"github.com/sagart-cactus/sprintfoundry/internal/agent/sandboxed"
	"github.com/sagart-cactus/sprintfoundry/internal/container"
	"github.com/sagart-cactus/sprintfoundry/internal/local"
	"github.com/sagart-cactus/sprintfoundry/internal/runnerimage"
	"github.com/sagart-cactus/sprintfoundry/internal/runspec"
)

// draftProbeScript stands in for Codex in the reviewer's sandbox. It asks
// the preview, a host by name, an address on the internet and the machine
// the containers run on, writes what each answered into the rationale, and
// stays a few seconds so the test can look at the preview's networks.
const draftProbeScript = `ask() { code=$(curl -s -o /dev/null -m 5 -w '%{http_code}' "$1" 2>/dev/null); echo "$2 $code exit=$?"; }
{
  ask "$PREVIEW_URL/healthz" preview
  ask http://example.com/ name
  ask http://1.1.1.1/ address
  ask http://host.containers.internal:55433/ host
} > rationale.md
printf 'version: 1\nchecks: []\n' > checks.yaml
echo "The preview answered." > interface.md
sleep 5`

// runtimeBin is the binary container.CLI{} runs.
func runtimeBin() string {
	for _, candidate := range []string{"docker", "podman"} {
		if _, err := exec.LookPath(candidate); err == nil {
			return candidate
		}
	}
	return "docker"
}

func runtimeLines(t *testing.T, args ...string) []string {
	t.Helper()
	out, err := exec.Command(runtimeBin(), args...).Output()
	if err != nil {
		t.Fatalf("%s %v: %v", runtimeBin(), args, err)
	}
	return strings.Fields(string(out))
}

// The real draftWith, with a stub in place of Codex: the preview of the
// unchanged application joins the reviewer's internal network and no other,
// the reviewer reaches it there and reaches nothing else, and nothing of the
// draft is left afterwards.
func TestDraftWithReachesOnlyThePreview(t *testing.T) {
	cli := container.CLI{}
	probe, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	skip := func(reason string) {
		if os.Getenv("CI") != "" && os.Getenv("SPRINTFOUNDRY_NO_CONTAINERS") == "" {
			t.Fatalf("%s; in CI this test must not be skipped silently", reason)
		}
		t.Skip(reason)
	}
	if err := cli.Available(probe); err != nil {
		skip("no container runtime: " + err.Error())
	}
	if _, err := runnerimage.ProgramBinary(runnerimage.Proxy, cli.Arch(probe)); errors.Is(err, runnerimage.ErrNotEmbedded) {
		skip(err.Error())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	home := local.Home{Dir: filepath.Join(t.TempDir(), "home")}
	if err := os.MkdirAll(home.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = home.Down(ctx, cli, true)
	})
	env := &environment{home: home, cli: cli}
	labels := home.Labels()
	label := ""
	for k, v := range labels {
		label = k + "=" + v
	}

	// The unchanged application: the demo app, built without network as a
	// base build is.
	specText, err := os.ReadFile(demoRunSpec())
	if err != nil {
		t.Fatal(err)
	}
	spec, err := runspec.Parse(specText)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, name := range []string{"app.py", "Dockerfile"} {
		if files[name], err = os.ReadFile(filepath.Join("..", "..", "internal", "demo", "app", name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, base := range spec.Build.BaseImages {
		if err := cli.Pull(ctx, base); err != nil {
			t.Fatal(err)
		}
	}
	baseImage, err := cli.Build(ctx, sandboxed.TarOf(files), container.BuildOptions{Dockerfile: spec.Build.Dockerfile, Network: spec.Build.Network, Labels: labels})
	if err != nil {
		t.Fatal(err)
	}

	// While the draft runs, find the preview and the networks it is on.
	type seen struct {
		preview  string
		networks []string
		internal []string
	}
	found := make(chan seen, 1)
	go func() {
		defer close(found)
		for ctx.Err() == nil {
			for _, name := range runtimeLinesQuiet("ps", "--filter", "label="+label, "--format", "{{.Names}}") {
				if !strings.HasSuffix(name, "-preview") {
					continue
				}
				s := seen{preview: name, networks: runtimeLinesQuiet("inspect", "--type", "container", "--format",
					"{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}", name)}
				for _, n := range s.networks {
					s.internal = append(s.internal, runtimeLinesQuiet("network", "inspect", "--format", "{{.Internal}}", n)...)
				}
				if len(s.networks) > 0 {
					found <- s
					return
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()

	d, err := draftWith(ctx, env, draftArgs{
		Task:  reviewer.Task{IssueText: "# Export invoices\n\nAs an owner I can export my invoices as CSV.\n"},
		Model: "unused", Upstream: "http://127.0.0.1:9", Key: "sk-fake-draft-test", MaxRequests: 1,
		BaseImage: baseImage, Spec: spec, Labels: labels, script: draftProbeScript,
	})
	if err != nil {
		t.Fatalf("draftWith: %v", err)
	}
	t.Logf("what the sandbox reached:\n%s", d.Rationale)
	answers := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(d.Rationale), "\n") {
		host, answer, _ := strings.Cut(line, " ")
		answers[host] = answer
	}
	if answers["preview"] != "200 exit=0" {
		t.Errorf("the preview answered %q, want 200:\n%s", answers["preview"], d.Rationale)
	}
	for _, other := range []string{"name", "address", "host"} {
		if a := answers[other]; a == "" || strings.HasSuffix(a, " exit=0") {
			t.Errorf("the sandbox reached %s: %q\n%s", other, a, d.Rationale)
		}
	}
	if string(d.Suite) != "version: 1\nchecks: []\n" {
		t.Errorf("suite %q", d.Suite)
	}

	s, ok := <-found
	if !ok {
		t.Fatal("the preview was never seen running")
	}
	if len(s.networks) != 1 || !strings.HasSuffix(s.networks[0], "-sbx") || len(s.internal) != 1 || s.internal[0] != "true" {
		t.Errorf("preview %s is on networks %v (internal %v), want the reviewer's internal network alone", s.preview, s.networks, s.internal)
	}

	if left := runtimeLines(t, "ps", "--all", "--filter", "label="+label, "--format", "{{.Names}}"); len(left) != 0 {
		t.Errorf("containers left after the draft: %v", left)
	}
	if left := runtimeLines(t, "network", "ls", "--filter", "label="+label, "--format", "{{.Name}}"); len(left) != 0 {
		t.Errorf("networks left after the draft: %v", left)
	}
}

// runtimeLinesQuiet is runtimeLines for the watcher goroutine: a container
// that went away between two calls is no error.
func runtimeLinesQuiet(args ...string) []string {
	out, _ := exec.Command(runtimeBin(), args...).Output()
	return strings.Fields(string(out))
}

// A preview without a health path is refused before anything is started.
func TestWaitForPreviewNeedsAHealthPath(t *testing.T) {
	cli := container.CLI{Bin: filepath.Join(t.TempDir(), "no-runtime")}
	err := waitForPreview(context.Background(), cli, "image", "net", "probe", "http://preview:8080", runspec.Health{Status: 200}, nil)
	if err == nil || !strings.Contains(err.Error(), "no health path") {
		t.Errorf("err = %v", err)
	}
}
