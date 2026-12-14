// Package sandboxed runs an existing command-line coding agent inside a
// sandbox and turns what it did into a change the controller can import: a
// patch against the parent commit and the tree hash it ended with.
//
// The agent gets a fresh sandbox each round with the parent commit's files
// (no history), the previous round's change applied, and a task file
// with the criteria and the feedback, nothing more. It never sees the check
// suite, the run spec or any credential.
package sandboxed

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sagart-cactus/sprintfoundry/internal/agent"
	"github.com/sagart-cactus/sprintfoundry/internal/gitimport"
	"github.com/sagart-cactus/sprintfoundry/internal/sandbox"
	"github.com/sagart-cactus/sprintfoundry/internal/skills"
)

// Agent runs one command-line agent in a sandbox per round.
type Agent struct {
	Label   string
	Sandbox sandbox.Sandbox
	// Spec describes the sandbox. Workdir is ignored; the repository is
	// always cloned to /workspace/repo.
	Spec  sandbox.Spec
	Guard sandbox.Guard
	// Store and Parent are the controller's bare repository and the commit
	// the builder starts from.
	Store  string
	Parent string
	// Script is the shell script that runs the agent inside the sandbox, in
	// /workspace/repo, with the task at /sf/task.md. It must not need to
	// write anywhere but /workspace and /home/agent.
	Script string
	// Skills are the role's skills. They are copied into the sandbox's home
	// directory, outside the checkout, so they never become part of the patch.
	Skills []skills.Skill
	// Timeout bounds one round. Zero means 30 minutes.
	Timeout time.Duration
	// Log, when set, receives the tail of the agent's own output after each
	// round, for the person watching.
	Log func(format string, args ...any)

	previous *agent.Change
}

var _ agent.Agent = (*Agent)(nil)

// ErrNoChange is returned when the agent left the repository as it was.
var ErrNoChange = errors.New("sandboxed: the agent made no change")

var objectID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func (a *Agent) Name() string { return a.Label }

// Run gives the agent one round.
func (a *Agent) Run(ctx context.Context, _ sandbox.Sandbox, _ string, task agent.Task) (agent.Change, error) {
	if !objectID.MatchString(a.Parent) {
		return agent.Change{}, fmt.Errorf("sandboxed: parent %q is not a full commit ID", a.Parent)
	}
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	spec := a.Spec
	spec.Workdir = "/workspace"
	validated, err := spec.Validate(a.Guard)
	if err != nil {
		return agent.Change{}, err
	}
	bundle, base, err := a.bundle(ctx)
	if err != nil {
		return agent.Change{}, err
	}

	id, err := a.Sandbox.Create(ctx, validated)
	if err != nil {
		return agent.Change{}, err
	}
	defer a.Sandbox.Destroy(context.WithoutCancel(ctx), id)

	inputs := map[string][]byte{"repo.bundle": bundle, "task.md": []byte(TaskText(task))}
	if task.Previous != nil {
		inputs["previous.patch"] = task.Previous
	} else if a.previous != nil {
		inputs["previous.patch"] = a.previous.Patch
	}
	if err := a.Sandbox.CopyIn(ctx, id, "/sf", TarOf(inputs)); err != nil {
		return agent.Change{}, err
	}

	sh := func(script string) (sandbox.Result, error) {
		return a.Sandbox.Exec(ctx, id, sandbox.Command{Args: []string{"sh", "-c", script}})
	}
	// A clone of a bundle only fetches branches, so fetch the one ref the
	// bundle holds by name.
	setup := "set -e; git init -q /workspace/repo; cd /workspace/repo; " +
		"git fetch -q /sf/repo.bundle refs/sprintfoundry/base; " +
		"git -c advice.detachedHead=false checkout -q --detach " + base + "; " +
		"git config user.name builder; git config user.email builder@sprintfoundry.invalid; " +
		"if [ -s /sf/previous.patch ]; then git apply --binary /sf/previous.patch; fi"
	if res, err := sh(setup); err != nil || res.ExitCode != 0 {
		return agent.Change{}, fmt.Errorf("sandboxed: prepare the repository: %v: %s", err, Tail(append(res.Stdout, res.Stderr...), 400))
	}

	// The skills go in the home directory, after the repository is ready,
	// so nothing of them can be in the checkout.
	if len(a.Skills) > 0 {
		in, err := SkillsTar(a.Skills)
		if err != nil {
			return agent.Change{}, err
		}
		if err := a.Sandbox.CopyIn(ctx, id, SkillsHome, in); err != nil {
			return agent.Change{}, fmt.Errorf("sandboxed: copy the skills: %w", err)
		}
	}

	// The agent may write without end. Keep only the last part of it.
	res, err := a.Sandbox.Exec(ctx, id, sandbox.Command{Args: []string{"sh", "-c", "cd /workspace/repo && " + a.Script},
		MaxOutput: 64 << 10, KeepTail: true})
	if a.Log != nil && (len(res.Stdout) > 0 || len(res.Stderr) > 0) {
		a.Log("%s output (last lines): %s", a.Label, Tail(append(res.Stdout, res.Stderr...), 600))
	}
	if err != nil {
		return agent.Change{}, fmt.Errorf("sandboxed: run %s: %w", a.Label, err)
	}
	if res.ExitCode != 0 {
		return agent.Change{}, fmt.Errorf("sandboxed: %s exited with %d: %s", a.Label, res.ExitCode, Tail(res.Stderr, 400))
	}

	treeOut, err := sh("cd /workspace/repo && git add -A && git write-tree")
	if err != nil || treeOut.ExitCode != 0 {
		return agent.Change{}, fmt.Errorf("sandboxed: read the result: %v %s", err, Tail(treeOut.Stderr, 400))
	}
	tree := strings.TrimSpace(string(treeOut.Stdout))
	if !objectID.MatchString(tree) {
		return agent.Change{}, fmt.Errorf("sandboxed: the sandbox reported tree %q", tree)
	}
	patchOut, err := a.Sandbox.Exec(ctx, id, sandbox.Command{
		Args:      []string{"sh", "-c", "cd /workspace/repo && git diff --binary --no-renames --cached " + base},
		MaxOutput: gitimport.MaxPatchBytes + 1})
	if err != nil || patchOut.ExitCode != 0 {
		return agent.Change{}, fmt.Errorf("sandboxed: export the change: %v %s", err, Tail(patchOut.Stderr, 400))
	}
	if patchOut.Truncated {
		return agent.Change{}, fmt.Errorf("sandboxed: the change is larger than %d bytes", gitimport.MaxPatchBytes)
	}
	if len(bytes.TrimSpace(patchOut.Stdout)) == 0 {
		return agent.Change{}, ErrNoChange
	}
	change := agent.Change{Patch: patchOut.Stdout, TestedTree: tree, Summary: Tail(res.Stdout, 2000)}
	// The description is optional: a builder that wrote none still hands
	// over its change, and a longer one is cut.
	desc, err := ReadOutput(ctx, a.Sandbox, id, DescriptionPath, MaxDescriptionBytes)
	if err == nil || errors.Is(err, ErrOutputTooLarge) {
		change.Title, change.Body = ParseDescription(desc)
	}
	a.previous = &change
	return change, nil
}

// bundle packs the parent commit's files into a git bundle, read from the
// controller's store. The bundle holds one commit with no history: the
// parent's tree under a new root commit. Old commits, and whatever they once
// contained, never reach the agent or the model provider. Because the tree
// is the parent's, a patch against the base applies to the parent the same.
func (a *Agent) bundle(ctx context.Context) ([]byte, string, error) {
	dir, err := os.MkdirTemp("", "sprintfoundry-bundle-*")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)
	date := "2000-01-01T00:00:00Z" // fixed, so the base commit is the same every round
	git := gitimport.Plumbing(a.Store, "", "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	base, err := git(ctx, nil, "commit-tree", a.Parent+"^{tree}", "-m", "base")
	if err != nil {
		return nil, "", fmt.Errorf("sandboxed: make the base commit: %w", err)
	}
	if _, err := git(ctx, nil, "update-ref", "refs/sprintfoundry/base", base); err != nil {
		return nil, "", fmt.Errorf("sandboxed: mark the base commit: %w", err)
	}
	path := filepath.Join(dir, "repo.bundle")
	if _, err := git(ctx, nil, "bundle", "create", "-q", path, "refs/sprintfoundry/base"); err != nil {
		return nil, "", fmt.Errorf("sandboxed: bundle the repository: %w", err)
	}
	data, err := os.ReadFile(path)
	return data, base, err
}

// TaskText is what the agent is told: the criteria, the feedback from the
// last evaluation, and the rules. It never contains a check.
func TaskText(task agent.Task) string {
	var b strings.Builder
	b.WriteString("You are working in a Git repository, in its root directory.\n")
	b.WriteString("Implement the change described below. Edit the files directly.\n\n")
	b.WriteString("Rules:\n- Do not commit, and do not change Git history or configuration.\n")
	b.WriteString("- Run the project's own tests if it has any.\n")
	b.WriteString("- Changing tests, the Dockerfile, CI or dependency files sends the change to a person for review.\n")
	b.WriteString("- When you are done, describe the whole change for its pull request in " + DescriptionPath + ", outside the\n")
	b.WriteString("  repository: a short title on the first line, a blank line, then the body in Markdown. Write it fresh\n")
	b.WriteString("  every time; it replaces any description you wrote before.\n\n")
	b.WriteString("## What to build\n\n")
	b.WriteString(strings.TrimSpace(task.Criteria))
	b.WriteString("\n")
	if len(task.Feedback) > 0 {
		b.WriteString("\n## Your previous attempt is already applied. An independent check found these problems\n\n")
		for _, f := range task.Feedback {
			fmt.Fprintf(&b, "- %s: %s\n", f.Criterion, f.Symptom)
		}
	}
	return b.String()
}

// DescriptionPath is where the builder describes its change for the pull
// request. It is outside the repository checkout, so it never becomes part
// of the patch.
const DescriptionPath = "/workspace/pull-request.md"

// MaxDescriptionBytes bounds what is read of the description. Anything
// longer is cut, and the controller cuts the body shorter still.
const MaxDescriptionBytes = 64 << 10

// ParseDescription splits a builder's description into a title, its first
// line that is not blank without a leading Markdown heading mark, and a
// body, the rest. Both come back as the builder wrote them otherwise.
func ParseDescription(raw []byte) (title, body string) {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	text = strings.TrimLeft(text, " \t\n")
	first, rest, _ := strings.Cut(text, "\n")
	title = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(first), "#"))
	return title, strings.Trim(rest, "\n")
}

// SkillsHome is the sandbox's home directory, where the agent looks for
// skills. Both builder and test specs set HOME to it.
const SkillsHome = "/home/agent"

// skillRoots are the directories under the home where agents look for
// skills: the shared one and Codex's own.
var skillRoots = []string{".agents/skills", ".codex/skills"}

// SkillsTar builds one tar with every skill under each of skillRoots.
// Directories are explicit and mode 0755; files keep the archive's mode.
// The owner is root: the extracting user cannot give files away, so as the
// agent image's non-root user the files end up its own, and as root they stay
// root's, which is readable and listable by everyone and not writable by the
// agent. Entries that are not files or directories, or that leave the skill's
// folder, are refused.
func SkillsTar(sk []skills.Skill) (*bytes.Buffer, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	made := map[string]bool{}
	dir := func(name string) error {
		if made[name] {
			return nil
		}
		made[name] = true
		return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o755})
	}
	dirs := func(name string) error { // name and every directory above it
		parts := strings.Split(name, "/")
		for i := range parts {
			if err := dir(strings.Join(parts[:i+1], "/")); err != nil {
				return err
			}
		}
		return nil
	}
	for _, s := range sk {
		if s.Name == "" || s.Name != path.Base(s.Name) || s.Name == "." || s.Name == ".." {
			return nil, fmt.Errorf("sandboxed: skill name %q is not a folder name", s.Name)
		}
		for _, root := range skillRoots {
			tr := tar.NewReader(bytes.NewReader(s.Archive))
			for {
				h, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return nil, fmt.Errorf("sandboxed: read skill %s: %w", s.Name, err)
				}
				clean := path.Clean(strings.TrimSuffix(h.Name, "/"))
				if clean != s.Name && !strings.HasPrefix(clean, s.Name+"/") {
					return nil, fmt.Errorf("sandboxed: skill %s has an entry %q outside its folder", s.Name, h.Name)
				}
				target := root + "/" + clean
				switch h.Typeflag {
				case tar.TypeDir:
					err = dirs(target)
				case tar.TypeReg:
					if err = dirs(path.Dir(target)); err == nil {
						mode := int64(0o644)
						if h.Mode&0o111 != 0 {
							mode = 0o755
						}
						if err = tw.WriteHeader(&tar.Header{Name: target, Mode: mode, Size: h.Size}); err == nil {
							_, err = io.Copy(tw, tr)
						}
					}
				default:
					return nil, fmt.Errorf("sandboxed: skill %s entry %q is not a file or a directory", s.Name, h.Name)
				}
				if err != nil {
					return nil, fmt.Errorf("sandboxed: pack skill %s: %w", s.Name, err)
				}
			}
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

// ErrNoOutput is returned by ReadOutput when the file is missing, or is not
// a regular file.
var ErrNoOutput = errors.New("sandboxed: no such output file")

// ErrOutputTooLarge is returned by ReadOutput, with the first limit bytes,
// when the file is longer than limit.
var ErrOutputTooLarge = errors.New("sandboxed: output file too large")

// ReadOutput reads a file an agent wrote in its sandbox, at most limit bytes.
// Only a regular file counts: a symbolic link, a directory or a FIFO is
// ErrNoOutput. A FIFO swapped in after the check would block the read, so
// the read is bounded to 10 seconds.
func ReadOutput(ctx context.Context, sb sandbox.Sandbox, id, path string, limit int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// The path and the bound are arguments, never part of the script.
	const read = `if [ -f "$1" ] && [ ! -L "$1" ]; then exec head -c "$2" "$1"; fi; exit 66`
	res, err := sb.Exec(ctx, id, sandbox.Command{
		Args: []string{"sh", "-c", read, "sh", path, strconv.Itoa(limit + 1)}, MaxOutput: limit + 1})
	switch {
	case err != nil:
		return nil, fmt.Errorf("sandboxed: read %s: %w", path, err)
	case res.ExitCode == 66:
		return nil, fmt.Errorf("%w: %s", ErrNoOutput, path)
	case res.ExitCode != 0:
		return nil, fmt.Errorf("sandboxed: read %s: exit %d: %s", path, res.ExitCode, Tail(res.Stderr, 200))
	case len(res.Stdout) > limit:
		return res.Stdout[:limit], fmt.Errorf("%w: %s is larger than %d bytes", ErrOutputTooLarge, path, limit)
	}
	return res.Stdout, nil
}

// TarOf packs files into a tar stream, each a regular file of mode 0644.
func TarOf(files map[string][]byte) *bytes.Buffer {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, data := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))})
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	return &buf
}

// Tail returns the end of the agent's output, made safe to print: control
// characters, which could rewrite what the person sees in a terminal, are
// replaced.
func Tail(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		s = s[len(s)-n:]
		for !utf8.ValidString(s) && len(s) > 0 {
			s = s[1:]
		}
		s = "…" + s
	}
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || r == utf8.RuneError {
			return '?'
		}
		return r
	}, s)
}

// Codex returns the script that runs Codex CLI against the proxy, which
// serves the OpenAI Responses API at proxyURL (for example
// http://sf-run-proxy:8080/v1), in the builder's checkout. Codex's own
// sandbox is turned off because the container is the sandbox; inside it,
// Codex's sandbox could not start.
func Codex(proxyURL, model string) (string, error) {
	return CodexIn("/workspace/repo", proxyURL, model)
}

var codexDir = regexp.MustCompile(`^(/[a-z0-9_-]+)+$`)

// CodexIn is Codex run in dir, an absolute path of plain lower-case names.
func CodexIn(dir, proxyURL, model string) (string, error) {
	if !codexDir.MatchString(dir) {
		return "", fmt.Errorf("sandboxed: directory %q is not of the expected form", dir)
	}
	if !regexp.MustCompile(`^http://[a-z0-9-]+:[0-9]+/v1$`).MatchString(proxyURL) {
		return "", fmt.Errorf("sandboxed: proxy URL %q is not of the expected form", proxyURL)
	}
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,95}$`).MatchString(model) {
		return "", fmt.Errorf("sandboxed: model %q is not a model name", model)
	}
	provider := `model_providers.sf={ name = "sprintfoundry proxy", base_url = "` + proxyURL + `", wire_api = "responses" }`
	// Codex refuses to start if its home directory does not exist, and the
	// sandbox's home is a fresh in-memory directory.
	return "mkdir -p \"${CODEX_HOME:-$HOME/.codex}\" && " +
		"codex exec --json --skip-git-repo-check --ephemeral --dangerously-bypass-approvals-and-sandbox " +
		"--cd " + dir + " -m " + model + " " +
		"-c '" + provider + "' -c 'model_provider=\"sf\"' " +
		"-c 'check_for_update_on_startup=false' -c 'analytics.enabled=false' " +
		// Web search runs on the provider's side; the proxy would refuse
		// every request that offers it.
		"-c 'web_search=\"disabled\"' " +
		"- < /sf/task.md", nil
}

// CodexImageDockerfile is the agent image: Node, Git, curl (the reviewer
// uses it to explore the preview) and a pinned Codex CLI.
// The controller builds it with network access; it contains nothing a
// builder wrote.
const CodexImageDockerfile = `FROM docker.io/library/node:22-bookworm-slim@sha256:e9f565d32859f0cbfb52125eafe8be39390f24dac302dc3cdf566e8ba3ab21ee
RUN apt-get update \
 && apt-get install -y --no-install-recommends git ca-certificates curl \
 && rm -rf /var/lib/apt/lists/* \
 && npm install -g @openai/codex@0.171.0 \
 && npm cache clean --force
USER node
`
