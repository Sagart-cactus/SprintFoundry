// Package reviewer runs the reviewer role: a command-line agent in a sandbox
// that reaches only the model proxy and a preview of the unchanged
// application. From the issue it drafts a check suite, interface notes for
// the builder and a rationale for the person who approves them.
//
// The reviewer never gets code, base or candidate, and its draft decides
// nothing by itself: a person approves it, and only the approved suite, run
// by the check runner, can pass a change. See
// docs/design/0011-roles-skills-and-drafted-checks.md.
package reviewer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sagart-cactus/sprintfoundry/internal/agent/sandboxed"
	"github.com/sagart-cactus/sprintfoundry/internal/checks"
	"github.com/sagart-cactus/sprintfoundry/internal/runspec"
	"github.com/sagart-cactus/sprintfoundry/internal/sandbox"
	"github.com/sagart-cactus/sprintfoundry/internal/skills"
)

// Draft is what the reviewer hands back, as it wrote it. The caller parses
// the suite and cleans the notes and the rationale before anyone sees them.
type Draft struct {
	Suite     []byte
	Interface string
	Rationale string
}

// Size bounds of the three output files. A file over its bound is an
// error, not cut: a cut suite could still parse with checks missing.
const (
	MaxSuiteBytes     = 256 << 10
	MaxInterfaceBytes = 64 << 10
	MaxRationaleBytes = 64 << 10
)

// Agent runs one command-line agent in a sandbox per draft.
type Agent struct {
	Label   string
	Sandbox sandbox.Sandbox
	// Spec describes the sandbox. Workdir is ignored; the agent works in
	// /workspace. The network must be proxy-only, on a network the preview
	// has joined (see containerbox.Network.Attach); Draft refuses any other.
	Spec sandbox.Spec
	// Guard must allow PREVIEW_URL, which Draft adds to the environment.
	Guard sandbox.Guard
	// Script is the shell script that runs the agent inside the sandbox, in
	// /workspace, with the task at /sf/task.md (see sandboxed.CodexIn).
	Script string
	// Skills are the reviewer's skills, copied into the sandbox's home.
	Skills []skills.Skill
	// Timeout bounds one draft. Zero means 30 minutes.
	Timeout time.Duration
	// Log, when set, receives the tail of the agent's own output.
	Log func(format string, args ...any)
}

// previewURL is a container's name and port on the sandbox network.
var previewURL = regexp.MustCompile(`^http://[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}:[0-9]{1,5}$`)

// Draft asks the agent for one draft. The sandbox gets the task and the
// skills, and nothing of the repository.
func (a *Agent) Draft(ctx context.Context, t Task) (Draft, error) {
	// The reviewer reaches the proxy and the preview, and nothing else.
	if a.Spec.Network != sandbox.NetworkProxyOnly {
		return Draft{}, fmt.Errorf("reviewer: the sandbox network must be %q, not %q", sandbox.NetworkProxyOnly, a.Spec.Network)
	}
	if !previewURL.MatchString(t.PreviewURL) {
		return Draft{}, fmt.Errorf("reviewer: preview URL %q is not of the form http://name:port", t.PreviewURL)
	}
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	spec := a.Spec
	spec.Workdir = "/workspace"
	spec.Env = maps.Clone(spec.Env)
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	spec.Env["PREVIEW_URL"] = t.PreviewURL
	validated, err := spec.Validate(a.Guard)
	if err != nil {
		return Draft{}, err
	}

	id, err := a.Sandbox.Create(ctx, validated)
	if err != nil {
		return Draft{}, err
	}
	defer a.Sandbox.Destroy(context.WithoutCancel(ctx), id)

	if err := a.Sandbox.CopyIn(ctx, id, "/sf", sandboxed.TarOf(map[string][]byte{"task.md": []byte(TaskText(t))})); err != nil {
		return Draft{}, err
	}
	if len(a.Skills) > 0 {
		in, err := sandboxed.SkillsTar(a.Skills)
		if err != nil {
			return Draft{}, err
		}
		if err := a.Sandbox.CopyIn(ctx, id, sandboxed.SkillsHome, in); err != nil {
			return Draft{}, fmt.Errorf("reviewer: copy the skills: %w", err)
		}
	}

	res, err := a.Sandbox.Exec(ctx, id, sandbox.Command{Args: []string{"sh", "-c", "cd /workspace && " + a.Script},
		MaxOutput: 64 << 10, KeepTail: true})
	if a.Log != nil && (len(res.Stdout) > 0 || len(res.Stderr) > 0) {
		a.Log("%s output (last lines): %s", a.Label, sandboxed.Tail(append(res.Stdout, res.Stderr...), 600))
	}
	if err != nil {
		return Draft{}, fmt.Errorf("reviewer: run %s: %w", a.Label, err)
	}
	if res.ExitCode != 0 {
		return Draft{}, fmt.Errorf("reviewer: %s exited with %d: %s", a.Label, res.ExitCode, sandboxed.Tail(res.Stderr, 400))
	}

	read := func(path string, limit int, required bool) ([]byte, error) {
		data, err := sandboxed.ReadOutput(ctx, a.Sandbox, id, path, limit)
		switch {
		case errors.Is(err, sandboxed.ErrNoOutput) && !required:
			return nil, nil
		case errors.Is(err, sandboxed.ErrNoOutput):
			return nil, fmt.Errorf("reviewer: %s wrote no %s, or it is not a regular file", a.Label, path)
		case err != nil:
			return nil, fmt.Errorf("reviewer: %w", err)
		}
		return data, nil
	}
	var d Draft
	if d.Suite, err = read(SuitePath, MaxSuiteBytes, true); err != nil {
		return Draft{}, err
	}
	notes, err := read(InterfacePath, MaxInterfaceBytes, false)
	if err != nil {
		return Draft{}, err
	}
	rationale, err := read(RationalePath, MaxRationaleBytes, false)
	if err != nil {
		return Draft{}, err
	}
	d.Interface, d.Rationale = string(notes), string(rationale)
	return d, nil
}

// Validate refuses a parsed draft that names an actor the run spec does not
// define, so the person learns it before approving rather than when the
// checks run. The parser already refuses a path that is not on the preview.
func Validate(s checks.Suite, spec runspec.Spec) error {
	for _, actor := range s.Actors {
		if _, ok := spec.Actors[actor]; !ok {
			defined := slices.Sorted(maps.Keys(spec.Actors))
			return fmt.Errorf("reviewer: the draft names actor %q, which the run spec does not define; it defines: %s",
				actor, strings.Join(defined, ", "))
		}
	}
	return nil
}
