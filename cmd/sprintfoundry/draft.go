package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/sagart-cactus/sprintfoundry/internal/agent/reviewer"
	"github.com/sagart-cactus/sprintfoundry/internal/agent/sandboxed"
	"github.com/sagart-cactus/sprintfoundry/internal/checks"
	"github.com/sagart-cactus/sprintfoundry/internal/container"
	"github.com/sagart-cactus/sprintfoundry/internal/controller"
	"github.com/sagart-cactus/sprintfoundry/internal/evaluate"
	"github.com/sagart-cactus/sprintfoundry/internal/forge/github"
	"github.com/sagart-cactus/sprintfoundry/internal/forge/linear"
	"github.com/sagart-cactus/sprintfoundry/internal/runnerimage"
	"github.com/sagart-cactus/sprintfoundry/internal/runspec"
	"github.com/sagart-cactus/sprintfoundry/internal/sandbox"
	"github.com/sagart-cactus/sprintfoundry/internal/sandbox/containerbox"
	"github.com/sagart-cactus/sprintfoundry/internal/skills"
	"github.com/sagart-cactus/sprintfoundry/internal/store/postgres"
)

// approveRemote is what approve asks GitHub and Linear. Tests replace it.
type approveRemote interface {
	// issue reads issue number of repo on GitHub, or, when linearKey is
	// set, that Linear issue.
	issue(ctx context.Context, repo string, number int, linearKey string) (approvedIssue, error)
	// branchHead returns the branch, the default branch when branch is
	// empty, and the commit it points at.
	branchHead(ctx context.Context, repo, branch string) (string, string, error)
	// fetch copies a commit of repo into the controller's bare store.
	fetch(ctx context.Context, storeDir, repo, commit string) error
	// ghToken is the GitHub token it uses: a secret no skill may hold.
	ghToken() string
}

// approveRemoteWith connects to GitHub with the operator's `gh` login.
var approveRemoteWith = func(ctx context.Context) (approveRemote, error) {
	token, err := github.TokenFromGH(ctx)
	if err != nil {
		return nil, err
	}
	return &githubRemote{token: token, client: &github.Client{Token: token}}, nil
}

// openApproveEnv opens the environment approve works in.
var openApproveEnv = open

type githubRemote struct {
	token  string
	client *github.Client
}

func (r *githubRemote) issue(ctx context.Context, repo string, number int, linearKey string) (approvedIssue, error) {
	if linearKey != "" {
		apiKey, err := linear.KeyFromEnv()
		if err != nil {
			return approvedIssue{}, err
		}
		li, err := (&linear.Client{Key: apiKey}).GetIssue(ctx, linearKey)
		if err != nil {
			return approvedIssue{}, err
		}
		return approvedIssue{source: postgres.SourceLinear, key: li.Identifier, uid: li.ID, title: li.Title, body: li.Description, open: li.Open()}, nil
	}
	gi, err := r.client.GetIssue(ctx, repo, number)
	if err != nil {
		return approvedIssue{}, err
	}
	return approvedIssue{source: postgres.SourceGitHub, number: gi.Number, title: gi.Title, body: gi.Body,
		open: !gi.PullRequest && gi.State == "open"}, nil
}

func (r *githubRemote) branchHead(ctx context.Context, repo, branch string) (string, string, error) {
	if branch == "" {
		var err error
		if branch, err = r.client.DefaultBranch(ctx, repo); err != nil {
			return "", "", err
		}
	}
	head, found, err := (&github.Repo{Client: r.client, Name: repo, Token: r.token}).FindBranch(ctx, branch)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", fmt.Errorf("branch %q not found on %s", branch, repo)
	}
	return branch, head, nil
}

func (r *githubRemote) ghToken() string { return r.token }

func (r *githubRemote) fetch(ctx context.Context, storeDir, repo, commit string) error {
	return github.Fetch(ctx, storeDir, repo, commit, r.token)
}

// approval is one `approve` call for one issue.
type approval struct {
	env    *environment
	remote approveRemote
	// repo is owner/name; repository is github.com/owner/name.
	repo, repository string
	issue            approvedIssue
	// issueText is the issue text as it is frozen; issueDigest its digest,
	// which keys the allowance and the request cap.
	issueText   []byte
	issueDigest string
	specPath    string
	again       bool
	// command starts every command a person is told to run next.
	command        []string
	stdout, stderr io.Writer
}

// commandFlags are the flags every follow-up command repeats: the home, the
// repository, the issue, the run spec, and the reviewer settings given.
func (a *approval) commandFlags(fs *flag.FlagSet, home string) []string {
	var out []string
	if home != "" {
		out = append(out, "--home", home)
	}
	out = append(out, "--repo", a.repo)
	out = append(out, a.issue.flag()...)
	if a.specPath != "" {
		out = append(out, "--runspec", a.specPath)
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "reviewer-model", "upstream", "max-requests", "request-cap":
			out = append(out, "--"+f.Name, f.Value.String())
		}
	})
	return out
}

// commandWith is the follow-up command with more flags.
func (a *approval) commandWith(more ...string) string {
	return shellQuote(append(append([]string(nil), a.command...), more...))
}

// runSpec returns the run spec: --runspec, or the one registered for the
// repository.
func (a *approval) runSpec(ctx context.Context) ([]byte, runspec.Spec, error) {
	var text []byte
	var err error
	if a.specPath != "" {
		if text, err = os.ReadFile(a.specPath); err != nil {
			return nil, runspec.Spec{}, err
		}
	} else {
		reg, err := a.env.store.Registered(ctx, a.repository)
		if err != nil && !errors.Is(err, postgres.ErrNotFound) {
			return nil, runspec.Spec{}, err
		}
		if reg.RunSpecDigest == "" {
			return nil, runspec.Spec{}, fmt.Errorf("%s has no registered run spec; pass --runspec", a.repository)
		}
		if text, err = a.env.store.GetInput(ctx, reg.RunSpecDigest); err != nil {
			return nil, runspec.Spec{}, err
		}
	}
	spec, err := runspec.Parse(text)
	if err != nil {
		return nil, runspec.Spec{}, err
	}
	return text, spec, nil
}

// base resolves the target branch, the registered one or the default, and
// the commit at its head.
func (a *approval) base(ctx context.Context) (branch, commit string, err error) {
	reg, err := a.env.store.Registered(ctx, a.repository)
	if err != nil && !errors.Is(err, postgres.ErrNotFound) {
		return "", "", err
	}
	return a.remote.branchHead(ctx, a.repo, reg.Branch)
}

// fetch copies a commit into the controller's store of the repository.
func (a *approval) fetch(ctx context.Context, commit string) (string, error) {
	storeDir := a.env.home.Path("repos", strings.ToLower(a.repo)+".git")
	if err := os.MkdirAll(filepath.Dir(storeDir), 0o700); err != nil {
		return "", err
	}
	return storeDir, a.remote.fetch(ctx, storeDir, a.repo, commit)
}

// jobInputs are what a job is created from.
type jobInputs struct {
	criteria, suite []byte
	// suiteDigest, when set, is the digest the suite must parse to.
	suiteDigest string
	// spec, when set, is the run spec; otherwise --runspec or the
	// registered one.
	spec                          []byte
	base, branch                  string
	builderSkills, reviewerSkills string
}

// jobID is the ID of the job this approval creates. It follows the issue
// text, not the criteria with notes, so every draft of one text names the
// same job.
func (a *approval) jobID() string {
	if a.issue.source == postgres.SourceLinear {
		return linearJobID(a.repository, a.issue.key, a.issueDigest)
	}
	return jobID(a.repository, a.issue.number, a.issueDigest)
}

// refuseEarlierJobs runs before anything is drafted, reserved, built or
// approved. A job for this text of the issue already exists: no draft of it
// could ever be approved, --again or not. Jobs for other texts of the issue
// would leave this one with a fresh allowance and request cap: that needs
// --again.
func (a *approval) refuseEarlierJobs(ctx context.Context) error {
	jobs, err := a.env.store.Jobs(ctx)
	if err != nil {
		return err
	}
	id := a.jobID()
	var earlier []string
	for _, j := range jobs {
		// A GitHub issue belongs to its repository. A Linear issue does not,
		// so a job for it in any repository counts; an issue that moved to
		// another team keeps its Linear ID.
		same := j.Source == a.issue.source && j.IssueRef() == a.issue.ref() && j.Repository == a.repository
		if a.issue.source == postgres.SourceLinear {
			same = j.Source == a.issue.source && j.IssueUID == a.issue.uid
		}
		// The same text in the same repository is this job, also for a
		// Linear issue whose identifier, and so its job ID, changed since.
		if j.ID == id || (same && j.Repository == a.repository && j.IssueDigest == a.issueDigest) {
			return fmt.Errorf("issue %s is already approved as job %s (%s) with this text; the same text cannot be approved again, so nothing was drafted or approved",
				a.issue.ref(), j.ID, j.State)
		}
		if same {
			earlier = append(earlier, fmt.Sprintf("%s in %s (%s)", j.ID, strings.TrimPrefix(j.Repository, "github.com/"), j.State))
		}
	}
	if len(earlier) > 0 && !a.again {
		return fmt.Errorf("issue %s already has jobs: %s. A new job starts with a new evaluation allowance and request cap; pass --again if that is what you want", a.issue.ref(), strings.Join(earlier, ", "))
	}
	return nil
}

// createJob freezes the inputs and creates the job. A job is named by the
// issue text, not by the criteria with notes: the allowance, the cap and
// the job's uniqueness follow the issue text.
func (a *approval) createJob(ctx context.Context, in jobInputs) (int, error) {
	if err := a.refuseEarlierJobs(ctx); err != nil {
		return 0, err
	}
	spec := in.spec
	if spec == nil {
		var err error
		if spec, _, err = a.runSpec(ctx); err != nil {
			return 0, err
		}
	}
	parsed, err := controller.ParseInputs(in.criteria, in.suite, spec)
	if err != nil {
		return 0, err
	}
	if in.suiteDigest != "" && parsed.SuiteDigest() != in.suiteDigest {
		return 0, fmt.Errorf("the stored suite parses to %s, not %s", parsed.SuiteDigest(), in.suiteDigest)
	}

	job := postgres.Job{ID: a.jobID(), Repository: a.repository, Source: a.issue.source,
		Issue: a.issue.number, IssueKey: a.issue.key, IssueUID: a.issue.uid, IssueTitle: strings.TrimSpace(a.issue.title),
		Base: in.base, BaseBranch: in.branch, IssueDigest: a.issueDigest, BuilderSkills: in.builderSkills, ReviewerSkills: in.reviewerSkills}
	if job.Inputs.CriteriaDigest, err = a.env.store.PutInput(ctx, "criteria", in.criteria); err != nil {
		return 0, err
	}
	job.Inputs.SuiteDigest, job.Inputs.RunSpecDigest = parsed.SuiteDigest(), parsed.Spec().Digest()
	if err := a.env.store.PutInputAs(ctx, "check-suite", job.Inputs.SuiteDigest, in.suite); err != nil {
		return 0, err
	}
	if err := a.env.store.PutInputAs(ctx, "run-spec", job.Inputs.RunSpecDigest, spec); err != nil {
		return 0, err
	}
	if err := a.env.store.CreateJob(ctx, job); err != nil {
		return 0, err
	}
	fmt.Fprintf(a.stdout, "Approved job %s: issue %s, built on %s at %s.\n`sprintfoundry serve` runs it.\n", job.ID, a.issue.ref(), printable(in.branch), in.base[:12])
	return 0, nil
}

// draftArgs is everything one draft by the reviewer needs.
type draftArgs struct {
	// Task is the reviewer's task; draftWith sets its PreviewURL.
	Task reviewer.Task
	// Skills are the reviewer's frozen skills.
	Skills               []skills.Skill
	Model, Upstream, Key string
	// MaxRequests is the proxy's budget for this draft, as reserved.
	MaxRequests int64
	// BaseImage is the unchanged application, built from the base commit.
	BaseImage string
	Spec      runspec.Spec
	Labels    map[string]string
	// script, when set, runs in the reviewer's sandbox instead of Codex.
	// Only tests set it.
	script string
}

// reviewerMaxTokens caps the output of each reviewer model request, as
// serve's default caps the builder's.
const reviewerMaxTokens = 32000

// draftWith runs the reviewer once. It starts a sandbox network of its own
// with a proxy whose budget is what was reserved, starts the unchanged
// application on that network's internal side only, waits until it is
// healthy and lets the reviewer draft against it. The preview is removed
// before the network, whatever happens. Tests replace it.
var draftWith = func(ctx context.Context, env *environment, a draftArgs) (reviewer.Draft, error) {
	proxyImage, err := runnerimage.BuildProgram(ctx, env.cli, runnerimage.Proxy, a.Labels)
	if err != nil {
		return reviewer.Draft{}, err
	}
	agentImage, err := buildCodexImage(ctx, env, a.Labels)
	if err != nil {
		return reviewer.Draft{}, err
	}
	runID, err := randomRunID("draft")
	if err != nil {
		return reviewer.Draft{}, err
	}
	net, err := containerbox.StartNetwork(ctx, env.cli, runID, containerbox.ProxyConfig{Image: proxyImage, Preset: "openai-responses",
		Upstream: a.Upstream, Key: a.Key, MaxRequests: a.MaxRequests, Model: a.Model, MaxTokens: reviewerMaxTokens, TempDir: env.home.Dir}, a.Labels)
	if err != nil {
		return reviewer.Draft{}, err
	}
	defer net.Close(context.WithoutCancel(ctx))
	// Deferred after Close, so it runs first: a network that still has a
	// member is not removed.
	preview, probe := "sf-"+runID+"-preview", "sf-"+runID+"-probe"
	defer func() { _ = env.cli.Remove(context.WithoutCancel(ctx), preview, probe) }()
	// The preview joins the internal network and nothing else, so it has no
	// route out; the reviewer reaches it there by name.
	if _, err := env.cli.Run(ctx, container.RunOptions{Name: preview, Image: a.BaseImage, Network: net.Internal,
		Env: a.Spec.Preview.Env, Labels: a.Labels, MemoryMB: 512, CPUs: 1, PIDs: 256}); err != nil {
		return reviewer.Draft{}, fmt.Errorf("start the preview of the unchanged application: %w", err)
	}
	previewURL := "http://" + preview + ":" + strconv.Itoa(a.Spec.Preview.Port)
	if err := waitForPreview(ctx, env.cli, agentImage, net.Internal, probe, previewURL, a.Spec.Preview.Health, a.Labels); err != nil {
		return reviewer.Draft{}, err
	}

	script := a.script
	if script == "" {
		if script, err = sandboxed.CodexIn("/workspace", "http://"+net.ProxyHost+":8080/v1", a.Model); err != nil {
			return reviewer.Draft{}, err
		}
	}
	work, err := os.MkdirTemp(env.home.Dir, ".draft-")
	if err != nil {
		return reviewer.Draft{}, err
	}
	defer os.RemoveAll(work)
	agent := &reviewer.Agent{
		Label:   "Codex CLI",
		Sandbox: &containerbox.Backend{CLI: env.cli, Network: net.Internal, Labels: a.Labels},
		Spec: sandbox.Spec{Image: agentImage, Network: sandbox.NetworkProxyOnly,
			Env: map[string]string{"HOME": "/home/agent", "CODEX_HOME": "/home/agent/.codex"}},
		Guard:  sandbox.Guard{WorkspaceRoot: work, AllowedEnv: []string{"HOME", "CODEX_HOME", "PREVIEW_URL"}, Secrets: []string{a.Key}},
		Script: script,
		Skills: a.Skills,
	}
	task := a.Task
	task.PreviewURL = previewURL
	return agent.Draft(ctx, task)
}

// waitForPreview asks the preview's health path from a short-lived container
// on the same internal network until it answers with the expected status.
// Without a health path there is nothing to wait for, and a preview that is
// not ready yet would look like one that answers nothing: it is refused, as
// the run spec parser refuses it.
func waitForPreview(ctx context.Context, cli container.CLI, image, network, name, previewURL string, health runspec.Health, labels map[string]string) error {
	if !strings.HasPrefix(health.Path, "/") {
		return fmt.Errorf("the run spec gives no health path for the preview (%q), so its readiness cannot be checked", health.Path)
	}
	const script = `code=none
for i in $(seq 1 120); do
  code=$(curl -s -o /dev/null -m 3 -w '%{http_code}' "$SF_PROBE_URL") || code=none
  [ "$code" = "$SF_PROBE_STATUS" ] && exit 0
  sleep 0.5
done
echo "last answer: $code" >&2
exit 1`
	res, err := cli.RunOnce(ctx, container.RunOptions{Name: name, Image: image, Network: network, Labels: labels,
		Entrypoint: "sh", Args: []string{"-c", script}, MemoryMB: 128, CPUs: 0.5, PIDs: 64,
		Env: map[string]string{"SF_PROBE_URL": previewURL + health.Path, "SF_PROBE_STATUS": strconv.Itoa(health.Status)}}, nil)
	if err != nil {
		return fmt.Errorf("wait for the preview: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("the unchanged application did not answer %s with %d: %s", health.Path, health.Status, strings.TrimSpace(string(res.Stderr)))
	}
	return nil
}

// baselineWith runs a suite against the unchanged application. Tests
// replace it.
var baselineWith = func(ctx context.Context, env *environment, req evaluate.Request) (checks.Report, error) {
	runner, err := runnerimage.Build(ctx, env.cli, req.Labels)
	if err != nil {
		return checks.Report{}, err
	}
	req.RunnerImage = runner
	return evaluate.Baseline(ctx, env.cli, req)
}

// buildBaseWith builds the image of a commit. Tests replace it.
var buildBaseWith = func(ctx context.Context, env *environment, storeDir, commit string, spec runspec.Spec) (string, error) {
	return env.build(ctx, storeDir, commit, spec)
}

func randomRunID(prefix string) (string, error) {
	nonce := make([]byte, 3)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(nonce), nil
}

// cleanText cleans interface notes or a rationale like pull request text
// (design 0010) before anyone sees them or they join the criteria.
func cleanText(raw string) string {
	_, body := controller.CleanDescription("", raw, "", "")
	return strings.TrimSpace(body)
}

// editableNotes is cleaned notes as a person edits them. Cleaning escapes
// an '&' before a letter as "&amp;", and would escape that again; undoing
// it here makes the notes clean back to themselves when they are given
// with --interface unchanged.
func editableNotes(notes string) string {
	if notes == "" {
		return ""
	}
	return strings.ReplaceAll(notes, "&amp;", "&") + "\n"
}

// criteriaWithNotes is what the builder is given: the issue text, followed
// by the interface notes when there are any.
func criteriaWithNotes(issueText []byte, notes string) []byte {
	if notes == "" {
		return issueText
	}
	return []byte(string(issueText) + "\n## Interface notes\n\n" + notes + "\n")
}

// listDigest is the digest a skill list is frozen under; none for no skills.
func listDigest(l postgres.SkillList) string {
	if len(l) == 0 {
		return ""
	}
	return l.Digest()
}

func digestOf(v any) string {
	b, _ := json.Marshal(v) // strings only; cannot fail
	return postgres.Digest(b)
}

// draftDigest is the approval digest of a draft. It covers the repository,
// the issue, the issue text, the notes, the suite, the run spec, both skill
// lists, the base branch and the base commit; the notes and the issue text
// together also fix the criteria. A GitHub issue is named by its number, a
// Linear issue by Linear's own ID, which stays the same when its identifier
// changes.
func draftDigest(d postgres.Draft) string {
	notes := ""
	if d.Interface != "" {
		notes = postgres.Digest([]byte(d.Interface))
	}
	issue := d.IssueRef
	if d.Source == postgres.SourceLinear {
		issue = d.IssueUID
	}
	return digestOf(struct {
		Repository     string `json:"repository"`
		Source         string `json:"source"`
		Issue          string `json:"issue"`
		IssueDigest    string `json:"issue_digest"`
		Interface      string `json:"interface"`
		Suite          string `json:"suite"`
		RunSpec        string `json:"runspec"`
		BuilderSkills  string `json:"builder_skills"`
		ReviewerSkills string `json:"reviewer_skills"`
		BaseBranch     string `json:"base_branch"`
		Base           string `json:"base"`
	}{d.Repository, d.Source, issue, d.IssueDigest, notes, d.SuiteDigest, d.RunSpecDigest, d.BuilderSkills, d.ReviewerSkills, d.BaseBranch, d.Base})
}

// handWrittenDigest is the approval digest of a suite written by hand. It
// covers the criteria and both skill lists; the base is the branch head
// when the job is approved, as before drafts existed.
func handWrittenDigest(criteriaDigest, builderSkills, reviewerSkills string) string {
	return digestOf(struct {
		Criteria       string `json:"criteria"`
		BuilderSkills  string `json:"builder_skills"`
		ReviewerSkills string `json:"reviewer_skills"`
	}{criteriaDigest, builderSkills, reviewerSkills})
}

// draftYAML writes a suite back as a draft, with each check's baseline
// after its criterion, for a person to edit or the reviewer to redraft.
func draftYAML(s checks.Suite, wants map[string]checks.Baseline) ([]byte, error) {
	var doc yaml.Node
	if err := doc.Encode(s); err != nil {
		return nil, err
	}
	for i := 0; i+1 < len(doc.Content); i += 2 {
		if doc.Content[i].Value != "checks" {
			continue
		}
		for _, check := range doc.Content[i+1].Content {
			id, at := "", len(check.Content)
			for j := 0; j+1 < len(check.Content); j += 2 {
				switch check.Content[j].Value {
				case "id":
					id = check.Content[j+1].Value
				case "criterion":
					at = j + 2
				}
			}
			if want, ok := wants[id]; ok {
				check.Content = slices.Insert(check.Content, at,
					&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "baseline"},
					&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: string(want)})
			}
		}
	}
	return yaml.Marshal(&doc)
}

// reviewerSettings are the model and the budget of one draft.
type reviewerSettings struct {
	model, upstream, key string
	maxRequests          int64
	requestCap           int
}

// draftBase is what every draft is checked against: the frozen skill lists,
// the run spec and the base commit.
type draftBase struct {
	skills                        roleSkills
	builderSkills, reviewerSkills string
	specText                      []byte
	spec                          runspec.Spec
	branch, commit                string
}

func (a *approval) prepareDraft(ctx context.Context) (draftBase, error) {
	var b draftBase
	var err error
	if b.skills, err = resolveRoleSkills(ctx, a.env.store, a.repository); err != nil {
		return b, err
	}
	var frozen postgres.Job
	if err := b.skills.freeze(ctx, a.env.store, &frozen); err != nil {
		return b, err
	}
	b.builderSkills, b.reviewerSkills = frozen.BuilderSkills, frozen.ReviewerSkills
	if b.specText, b.spec, err = a.runSpec(ctx); err != nil {
		return b, err
	}
	if b.branch, b.commit, err = a.base(ctx); err != nil {
		return b, err
	}
	return b, nil
}

// buildBase fetches the base commit and builds the unchanged application.
func (a *approval) buildBase(ctx context.Context, b draftBase) (string, error) {
	storeDir, err := a.fetch(ctx, b.commit)
	if err != nil {
		return "", err
	}
	return buildBaseWith(ctx, a.env, storeDir, b.commit, b.spec)
}

// draftByReviewer asks the reviewer for a draft, a new one of previous when
// it is set, and shows it.
func (a *approval) draftByReviewer(ctx context.Context, rs reviewerSettings, previous *postgres.Draft, note string) (int, error) {
	if err := a.refuseEarlierJobs(ctx); err != nil {
		return 0, err
	}
	var earlier *reviewer.Draft
	if previous != nil {
		d, err := a.previousDraft(ctx, *previous)
		if err != nil {
			return 0, err
		}
		earlier = &d
	}
	b, err := a.prepareDraft(ctx)
	if err != nil {
		return 0, err
	}
	reviewerSkills, _, err := controller.LoadSkills(ctx, a.env.store, b.reviewerSkills)
	if err != nil {
		return 0, err
	}
	name, kind, err := skillHoldingSecret(reviewerSkills, modelKeySecret(rs.key), ghTokenSecret(a.remote.ghToken()), linearKeySecret())
	if err != nil {
		return 0, err
	}
	if kind != "" {
		return 0, fmt.Errorf("reviewer skill %s holds a secret (%s), so nothing was drafted; remove the secret from the skill", printable(name), kind)
	}
	// The reviewer's requests come from the pool the builder also draws on.
	// They are reserved before anything is built or asked of a model.
	if err := a.env.store.ReserveRequests(ctx, a.repository, a.issueDigest, int(rs.maxRequests), rs.requestCap); err != nil {
		if errors.Is(err, postgres.ErrRequestCapUsed) {
			return 0, fmt.Errorf("the model request cap of %d for issue %s in %s is used up by earlier drafts and builder attempts; nothing was drafted",
				rs.requestCap, a.issue.ref(), a.repo)
		}
		return 0, err
	}
	image, err := a.buildBase(ctx, b)
	if err != nil {
		return 0, err
	}
	actors := map[string]map[string]string{}
	for name, actor := range b.spec.Actors {
		actors[name] = actor.Headers
	}
	fmt.Fprintf(a.stderr, "The reviewer is drafting checks against %s at %s; this takes a few minutes.\n", a.repo, b.commit[:12])
	d, err := draftWith(ctx, a.env, draftArgs{
		Task:   reviewer.Task{IssueText: string(a.issueText), Actors: actors, PreviousDraft: earlier, Note: note},
		Skills: reviewerSkills, Model: rs.model, Upstream: rs.upstream, Key: rs.key, MaxRequests: rs.maxRequests,
		BaseImage: image, Spec: b.spec, Labels: a.env.home.Labels(),
	})
	if err != nil {
		return 0, err
	}
	suite, baselines, err := checks.ParseDraft(d.Suite)
	if err == nil {
		err = reviewer.Validate(suite, b.spec)
	}
	if err != nil {
		return 0, fmt.Errorf("the reviewer's draft cannot be used, so nothing was approved: %w. Run approve again for a new draft", err)
	}
	return a.showDraft(ctx, b, image, suite, baselines, d.Interface, d.Rationale)
}

// draftEdited shows a draft a person edited, with its baseline fields, as
// the reviewer's would be shown: run against the unchanged application and
// stored by its digest.
func (a *approval) draftEdited(ctx context.Context, suite checks.Suite, baselines map[string]checks.Baseline, rawNotes string) (int, error) {
	if err := a.refuseEarlierJobs(ctx); err != nil {
		return 0, err
	}
	b, err := a.prepareDraft(ctx)
	if err != nil {
		return 0, err
	}
	if err := reviewer.Validate(suite, b.spec); err != nil {
		return 0, err
	}
	image, err := a.buildBase(ctx, b)
	if err != nil {
		return 0, err
	}
	return a.showDraft(ctx, b, image, suite, baselines, rawNotes, "")
}

// showDraft runs a draft against the unchanged application, stores it by
// its approval digest and shows the person one screen.
func (a *approval) showDraft(ctx context.Context, b draftBase, image string, suite checks.Suite, baselines map[string]checks.Baseline, rawNotes, rawRationale string) (int, error) {
	notes, rationale := cleanText(rawNotes), cleanText(rawRationale)
	criteria := criteriaWithNotes(a.issueText, notes)
	// The frozen suite is the parsed one, without baseline fields, so it
	// parses back to the same digest.
	frozenSuite, err := yaml.Marshal(suite)
	if err != nil {
		return 0, err
	}
	parsed, err := controller.ParseInputs(criteria, frozenSuite, b.specText)
	if err != nil {
		return 0, fmt.Errorf("%w; nothing was approved", err)
	}
	if parsed.SuiteDigest() != suite.Digest() {
		return 0, fmt.Errorf("the draft suite does not parse back to its digest; nothing was approved")
	}
	runID, err := randomRunID("draft")
	if err != nil {
		return 0, err
	}
	report, err := baselineWith(ctx, a.env, evaluate.Request{RunID: runID, Candidate: image, Spec: b.spec, Suite: suite, Labels: a.env.home.Labels()})
	if err != nil {
		return 0, fmt.Errorf("run the draft against the unchanged application: %w", err)
	}
	results := checks.CompareBaseline(report, baselines)
	shown, err := json.Marshal(results)
	if err != nil {
		return 0, err
	}

	d := postgres.Draft{Repository: a.repository, Source: a.issue.source, IssueRef: a.issue.ref(), IssueUID: a.issue.uid, IssueDigest: a.issueDigest,
		Base: b.commit, BaseBranch: b.branch, SuiteDigest: suite.Digest(), RunSpecDigest: parsed.Spec().Digest(), Interface: notes, Rationale: rationale,
		BuilderSkills: b.builderSkills, ReviewerSkills: b.reviewerSkills, Baseline: shown}
	if d.CriteriaDigest, err = a.env.store.PutInput(ctx, "criteria", criteria); err != nil {
		return 0, err
	}
	if err := a.env.store.PutInputAs(ctx, "check-suite", d.SuiteDigest, frozenSuite); err != nil {
		return 0, err
	}
	if err := a.env.store.PutInputAs(ctx, "run-spec", d.RunSpecDigest, b.specText); err != nil {
		return 0, err
	}
	d.Digest = draftDigest(d)
	if err := a.env.store.PutDraft(ctx, d); err != nil {
		return 0, err
	}
	editable, err := draftYAML(suite, baselines)
	if err != nil {
		return 0, err
	}
	dir := a.env.home.Path("drafts", strings.TrimPrefix(d.Digest, "sha256:")[:16])
	checksFile, notesFile := filepath.Join(dir, "checks.yaml"), filepath.Join(dir, "interface.md")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	if err := errors.Join(os.WriteFile(checksFile, editable, 0o600), os.WriteFile(notesFile, []byte(editableNotes(notes)), 0o600)); err != nil {
		return 0, err
	}

	holdout := map[string]bool{}
	for _, c := range suite.Checks {
		holdout[c.ID] = c.Holdout
	}
	a.writeDraftScreen(d, results, holdout, b.skills, checksFile, notesFile)
	return 3, nil
}

// writeDraftScreen is the one screen a person approves a draft from.
// Everything that came from the issue, the reviewer or a file is made safe
// to print line by line.
func (a *approval) writeDraftScreen(d postgres.Draft, results []checks.BaselineResult, holdout map[string]bool, resolved roleSkills, checksFile, notesFile string) {
	w := a.stdout
	fmt.Fprintf(w, "The draft for issue %s, to be built on %s at %s (branch %s).\n\n", a.issue.ref(), a.repo, d.Base[:12], printable(d.BaseBranch))
	fmt.Fprintln(w, "The issue text, as it would be frozen:")
	quote(w, string(a.issueText))
	fmt.Fprintln(w, "\nThe interface notes the builder would be given with it:")
	if d.Interface == "" {
		fmt.Fprintln(w, "  (none: the builder gets the issue text alone)")
	} else {
		quote(w, d.Interface)
	}

	fmt.Fprintf(w, "\nThe checks, run against the unchanged application at %s:\n", d.Base[:12])
	flagged, holdouts := 0, 0
	for _, r := range results {
		label := "criterion " + r.Criterion
		if holdout[r.ID] {
			label += ", holdout"
			holdouts++
		}
		want := "no expectation"
		switch r.Want {
		case checks.BaselineFails:
			want = "expected to fail"
		case checks.BaselinePasses:
			want = "expected to pass"
		}
		line := fmt.Sprintf("  %s (%s): %s, %s", r.ID, label, want, r.Got)
		if r.Flag != "" {
			line += "  FLAGGED: " + r.Flag
			flagged++
		}
		fmt.Fprintln(w, printable(line))
	}
	if flagged > 0 {
		fmt.Fprintf(w, "%d of %d checks are flagged. Flags do not block approval; look at each one.\n", flagged, len(results))
	}
	if holdouts > 0 {
		fmt.Fprintln(w, "The builder never learns about holdout checks: make sure the notes say nothing about them.")
	}

	fmt.Fprintln(w, "\nThe reviewer's rationale:")
	if d.Rationale == "" {
		fmt.Fprintln(w, "  (none)")
	} else {
		quote(w, d.Rationale)
	}
	fmt.Fprintln(w)
	resolved.write(w)

	fmt.Fprintf(w, "\nApproval digest: %s\n", d.Digest)
	fmt.Fprintf(w, "The draft is also in %s and %s. To change it, edit them and run:\n  %s\n",
		printable(checksFile), printable(notesFile), a.commandWith("--checks", checksFile, "--interface", notesFile))
	fmt.Fprintf(w, "To ask the reviewer for a new draft:\n  %s\n", a.commandWith("--digest", d.Digest, "--redraft", "what to change"))
	fmt.Fprintf(w, "If this is what should be built, approve exactly this draft:\n  %s\n", a.commandWith("--digest", d.Digest))
}

// storedDraft reads the draft stored under digest and checks it is this
// issue's, for its text as it is now. A Linear issue is matched by Linear's
// own ID, so a draft stays approvable when the issue's identifier changes.
func (a *approval) storedDraft(ctx context.Context, digest string) (postgres.Draft, error) {
	d, err := a.env.store.GetDraft(ctx, digest)
	if errors.Is(err, postgres.ErrNotFound) {
		return d, fmt.Errorf("no draft is stored under %s; run approve without --digest for a new draft", digest)
	}
	if err != nil {
		return d, err
	}
	sameIssue := d.IssueRef == a.issue.ref()
	if a.issue.source == postgres.SourceLinear {
		sameIssue = d.IssueUID == a.issue.uid
	}
	if d.Repository != a.repository || d.Source != a.issue.source || !sameIssue {
		return d, fmt.Errorf("draft %s is for issue %s in %s, not issue %s in %s",
			digest, d.IssueRef, strings.TrimPrefix(d.Repository, "github.com/"), a.issue.ref(), a.repo)
	}
	if d.IssueDigest != a.issueDigest {
		return d, fmt.Errorf("issue %s changed since draft %s was shown; run approve without --digest for a new draft", a.issue.ref(), digest)
	}
	if draftDigest(d) != digest {
		return d, fmt.Errorf("the draft stored under %s does not match its digest", digest)
	}
	return d, nil
}

// previousDraft is a stored draft as the reviewer wrote it, baselines
// included, for a redraft.
func (a *approval) previousDraft(ctx context.Context, d postgres.Draft) (reviewer.Draft, error) {
	text, err := a.env.store.GetInput(ctx, d.SuiteDigest)
	if err != nil {
		return reviewer.Draft{}, err
	}
	suite, err := checks.Parse(text)
	if err != nil {
		return reviewer.Draft{}, err
	}
	var results []checks.BaselineResult
	if err := json.Unmarshal(d.Baseline, &results); err != nil {
		return reviewer.Draft{}, fmt.Errorf("draft %s: baseline: %w", d.Digest, err)
	}
	wants := map[string]checks.Baseline{}
	for _, r := range results {
		if r.Want != "" {
			wants[r.ID] = r.Want
		}
	}
	editable, err := draftYAML(suite, wants)
	if err != nil {
		return reviewer.Draft{}, err
	}
	return reviewer.Draft{Suite: editable, Interface: d.Interface, Rationale: d.Rationale}, nil
}

// approveDraft creates the job of a stored draft: its criteria, suite, run
// spec and skill lists, built on the commit it was checked against.
func (a *approval) approveDraft(ctx context.Context, digest string) (int, error) {
	d, err := a.storedDraft(ctx, digest)
	if err != nil {
		return 0, err
	}
	criteria := criteriaWithNotes(a.issueText, d.Interface)
	if postgres.Digest(criteria) != d.CriteriaDigest {
		return 0, fmt.Errorf("the draft stored under %s does not match its criteria", digest)
	}
	suite, err := a.env.store.GetInput(ctx, d.SuiteDigest)
	if err != nil {
		return 0, err
	}
	// The checks were drafted and run against the base under this run spec;
	// the job runs under it too, whatever is registered now.
	spec, err := a.env.store.GetInput(ctx, d.RunSpecDigest)
	if err != nil {
		return 0, fmt.Errorf("the run spec of draft %s: %w", digest, err)
	}
	if a.specPath != "" {
		_, given, err := a.runSpec(ctx)
		if err != nil {
			return 0, err
		}
		if given.Digest() != d.RunSpecDigest {
			return 0, fmt.Errorf("draft %s was made under another run spec than %s; approve it without --runspec, or run approve without --digest for a new draft under this one", digest, a.specPath)
		}
	}
	if _, err := a.fetch(ctx, d.Base); err != nil {
		return 0, err
	}
	return a.createJob(ctx, jobInputs{criteria: criteria, suite: suite, suiteDigest: d.SuiteDigest, spec: spec, base: d.Base, branch: d.BaseBranch,
		builderSkills: d.BuilderSkills, reviewerSkills: d.ReviewerSkills})
}
