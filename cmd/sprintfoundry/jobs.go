package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/sagart-cactus/sprintfoundry/internal/agent"
	"github.com/sagart-cactus/sprintfoundry/internal/agent/sandboxed"
	"github.com/sagart-cactus/sprintfoundry/internal/checks"
	"github.com/sagart-cactus/sprintfoundry/internal/controller"
	"github.com/sagart-cactus/sprintfoundry/internal/evaluate"
	"github.com/sagart-cactus/sprintfoundry/internal/evidence"
	"github.com/sagart-cactus/sprintfoundry/internal/forge/github"
	"github.com/sagart-cactus/sprintfoundry/internal/forge/linear"
	"github.com/sagart-cactus/sprintfoundry/internal/proxy"
	"github.com/sagart-cactus/sprintfoundry/internal/runnerimage"
	"github.com/sagart-cactus/sprintfoundry/internal/sandbox"
	"github.com/sagart-cactus/sprintfoundry/internal/sandbox/containerbox"
	"github.com/sagart-cactus/sprintfoundry/internal/signer"
	"github.com/sagart-cactus/sprintfoundry/internal/skills"
	"github.com/sagart-cactus/sprintfoundry/internal/store/postgres"
	"github.com/sagart-cactus/sprintfoundry/internal/textsafe"
)

// IssueLabel marks an issue as a request for SprintFoundry. It never starts
// a build by itself; the operator approves each issue.
const IssueLabel = "sprintfoundry"

// issueCriteria is the text an approved issue is frozen as. It refuses text
// a terminal could show differently from what is frozen: see hidden.
func issueCriteria(i github.Issue) ([]byte, error) { return criteriaText(i.Title, i.Body) }

// criteriaText freezes an issue's title and body, from GitHub or Linear.
func criteriaText(title, body string) ([]byte, error) {
	text := fmt.Sprintf("# %s\n\n%s\n", strings.TrimSpace(title), strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n")))
	if !utf8.ValidString(text) {
		return nil, errors.New("the issue text is not valid UTF-8")
	}
	for _, r := range text {
		if hidden(r) {
			return nil, fmt.Errorf("the issue text holds the invisible or control character %U, which a terminal may not show as it is; remove it from the issue", r)
		}
	}
	return []byte(text), nil
}

// hidden reports whether a terminal could show r as nothing, or as
// something else (see textsafe.Hidden).
func hidden(r rune) bool { return textsafe.Hidden(r) }

// printable makes text from issues, builders and job reasons safe to print
// as one line: everything hidden would refuse, newlines and tabs included,
// becomes \u{...}, and a backslash becomes \\, so an escape in the output
// always means an escaped character and no text can start a line of its own.
func printable(s string) string {
	var b strings.Builder
	for _, r := range strings.ToValidUTF8(s, "\uFFFD") {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n' || r == '\t' || hidden(r):
			fmt.Fprintf(&b, "\\u{%X}", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// shellQuote joins words into a command a shell reads back as the same words.
func shellQuote(words []string) string {
	out := make([]string, len(words))
	for i, w := range words {
		if w != "" && strings.Trim(w, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:@") == "" {
			out[i] = w
			continue
		}
		out[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
	}
	return strings.Join(out, " ")
}

// jobID names a job after its issue, its repository and its criteria.
func jobID(repository string, issue int, criteriaDigest string) string {
	return fmt.Sprintf("job-%d-%s", issue, postgres.Digest([]byte(repository + "\x00" + criteriaDigest))[len("sha256:"):][:8])
}

// linearJobID names a job for a Linear issue. Its branch then carries the
// identifier, which links the pull request to the issue in Linear.
func linearJobID(repository, key string, criteriaDigest string) string {
	return fmt.Sprintf("job-%s-%s", strings.ToLower(key), postgres.Digest([]byte(repository + "\x00" + key + "\x00" + criteriaDigest))[len("sha256:"):][:8])
}

// approvedIssue is the issue a job is approved from, wherever it lives.
type approvedIssue struct {
	source, key string
	uid         string // Linear's own ID for the issue
	number      int
	title, body string
	open        bool
}

func (i approvedIssue) ref() string {
	if i.source == postgres.SourceLinear {
		return i.key
	}
	return "#" + strconv.Itoa(i.number)
}

func (i approvedIssue) flag() []string {
	if i.source == postgres.SourceLinear {
		return []string{"--linear", i.key}
	}
	return []string{"--issue", strconv.Itoa(i.number)}
}

// modelKey is the key the proxy gives the model API: OPENAI_API_KEY, or
// none for a local plain-HTTP model. It never reaches a sandbox.
func modelKey(upstream string) (string, error) {
	if key := os.Getenv("OPENAI_API_KEY"); key != "" {
		return key, nil
	}
	if u, err := url.Parse(upstream); err == nil && u.Scheme == "http" && proxy.PlainHTTPHost(u.Hostname()) {
		return "no-key-needed-for-a-local-model", nil
	}
	return "", errors.New("set OPENAI_API_KEY; it is given to the proxy only, never to the sandbox")
}

func approveCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("approve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := homeFlag(fs)
	repo := fs.String("repo", "", "the GitHub repository, as owner/name (required)")
	issueNumber := fs.Int("issue", 0, "the GitHub issue whose text becomes the criteria")
	linearID := fs.String("linear", "", "the Linear issue, such as ENG-123, whose text becomes the criteria; needs "+linear.KeyEnv)
	checksPath := fs.String("checks", "", "a check suite for this issue, written by hand or a draft a person edited (default: the reviewer drafts one)")
	interfacePath := fs.String("interface", "", "interface notes for the builder, with --checks; they become part of the criteria")
	specPath := fs.String("runspec", "", "the run spec (default: the one registered for the repository)")
	digest := fs.String("digest", "", "the approval digest the first call printed; approves exactly what it showed")
	again := fs.Bool("again", false, "approve although the issue already has a job (a new job gets a new evaluation allowance)")
	redraft := fs.String("redraft", "", "ask the reviewer for a new draft of the draft --digest names, with this note")
	reviewerModel := fs.String("reviewer-model", "gpt-5", "the model the reviewer uses")
	upstream := fs.String("upstream", "https://api.openai.com", "the model API the proxy forwards to")
	maxRequests := fs.Int64("max-requests", 40, "the most model requests one draft may make")
	requestCap := fs.Int("request-cap", 240, "the most model requests reserved for one repository and issue text, across drafts and jobs")
	fs.Usage = func() {
		fmt.Fprint(stderr, "Usage: sprintfoundry approve --repo OWNER/NAME (--issue N | --linear ENG-123) [--checks F [--interface F]]\n"+
			"                           [--runspec F] [--digest D [--redraft NOTE]]\n\n"+
			"Freezes an issue's title and body as the criteria of a job, with a check suite, the run spec and\n"+
			"the skills registered for each role. The issue is a GitHub issue of the repository, or a Linear\n"+
			"issue; the change goes to the repository.\n\n"+
			"Without --checks, the reviewer drafts a check suite and interface notes against the unchanged\n"+
			"application at the head of the target branch, and the draft is run against it. One screen shows\n"+
			"the issue text, the notes, every check with what it did, the reviewer's rationale, the skills\n"+
			"each role would get and an approval digest. A second call with --digest approves exactly that\n"+
			"draft, built on that commit. --redraft asks the reviewer again with a note; every draft counts\n"+
			"against the request cap the builder also draws on.\n\n"+
			"With --checks, the suite is the person's. A draft they edited, with its baseline fields, is run\n"+
			"against the unchanged application again and shown as a draft. A suite without them is approved\n"+
			"as written: the first call shows the criteria and the skills, and a second call with --digest\n"+
			"approves exactly that, so an edit to the issue in between is caught. Later edits to the issue\n"+
			"change nothing.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !github.ValidRepo(*repo) || (*issueNumber < 1) == (*linearID == "") || fs.NArg() != 0 ||
		(*interfacePath != "" && *checksPath == "") || (*redraft != "" && (*digest == "" || *checksPath != "")) {
		fs.Usage()
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fail := func(err error) int { fmt.Fprintf(stderr, "sprintfoundry: %s\n", printable(err.Error())); return 1 }
	key, ok := linear.NormalIdentifier(*linearID)
	if *linearID != "" && !ok {
		return fail(fmt.Errorf("%s is not a Linear issue identifier such as ENG-123", *linearID))
	}

	// A suite the person gives is read first: whether it has baseline
	// fields decides what happens.
	var suite []byte
	var parsed checks.Suite
	var baselines map[string]checks.Baseline
	var rawNotes string
	if *checksPath != "" {
		var err error
		if suite, err = os.ReadFile(*checksPath); err != nil {
			return fail(err)
		}
		if parsed, baselines, err = checks.ParseDraft(suite); err != nil {
			return fail(fmt.Errorf("%s: %w", *checksPath, err))
		}
		if *interfacePath != "" {
			raw, err := os.ReadFile(*interfacePath)
			if err != nil {
				return fail(err)
			}
			rawNotes = string(raw)
		}
	}
	drafting := *checksPath == "" && (*digest == "" || *redraft != "")
	timeout := 5 * time.Minute
	switch {
	case drafting:
		timeout = 45 * time.Minute
	case len(baselines) > 0:
		timeout = 20 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var reviewerKey string
	if drafting {
		var err error
		if reviewerKey, err = modelKey(*upstream); err != nil {
			fmt.Fprintf(stderr, "sprintfoundry: %v\n", err)
			return 2
		}
	}

	remote, err := approveRemoteWith(ctx)
	if err != nil {
		return fail(err)
	}
	issue, err := remote.issue(ctx, *repo, *issueNumber, key)
	if err != nil {
		return fail(err)
	}
	if key != "" && issue.key != key {
		fmt.Fprintf(stdout, "%s is now %s.\n", key, printable(issue.key))
	}
	if !issue.open {
		return fail(fmt.Errorf("%s is not an open issue", issue.ref()))
	}
	issueText, err := criteriaText(issue.title, issue.body)
	if err != nil {
		return fail(err)
	}
	env, err := openApproveEnv(ctx, *home, func(string, ...any) {})
	if err != nil {
		return fail(err)
	}
	defer env.store.Close()

	a := &approval{env: env, remote: remote, repo: *repo, repository: githubRepository(*repo), issue: issue,
		issueText: issueText, issueDigest: postgres.Digest(issueText), specPath: *specPath, again: *again,
		stdout: stdout, stderr: stderr}
	a.command = append([]string{"sprintfoundry", "approve"}, a.commandFlags(fs, *home)...)
	var code int
	switch {
	case drafting:
		var previous *postgres.Draft
		if *redraft != "" {
			d, err := a.storedDraft(ctx, *digest)
			if err != nil {
				return fail(err)
			}
			previous = &d
		}
		code, err = a.draftByReviewer(ctx, reviewerSettings{model: *reviewerModel, upstream: *upstream, key: reviewerKey,
			maxRequests: *maxRequests, requestCap: *requestCap}, previous, *redraft)
	case *checksPath == "":
		code, err = a.approveDraft(ctx, *digest)
	case len(baselines) > 0:
		if *digest != "" {
			return fail(fmt.Errorf("%s has baseline fields, so the first call ran it against the unchanged application and stored it as a draft; approve that draft with --digest alone", *checksPath))
		}
		code, err = a.draftEdited(ctx, parsed, baselines, rawNotes)
	default:
		code, err = a.handWritten(ctx, suite, rawNotes, *digest, *checksPath, *interfacePath)
	}
	if err != nil {
		return fail(err)
	}
	return code
}

// handWritten approves a suite written by hand, as before drafts existed:
// no base build, and the base is the branch head at the second call. The
// approval digest covers the criteria and the skill lists.
func (a *approval) handWritten(ctx context.Context, suite []byte, rawNotes, digest, checksPath, interfacePath string) (int, error) {
	criteria := criteriaWithNotes(a.issueText, cleanText(rawNotes))
	// The skills each role gets are resolved now: shown on the first call,
	// frozen with the job on the second.
	resolved, err := resolveRoleSkills(ctx, a.env.store, a.repository)
	if err != nil {
		return 0, err
	}
	got := handWrittenDigest(postgres.Digest(criteria), listDigest(resolved.builder), listDigest(resolved.reviewer))
	if digest == "" {
		fmt.Fprintf(a.stdout, "The criteria for issue %s, to be built on %s, would be:\n\n", a.issue.ref(), a.repo)
		quote(a.stdout, string(criteria))
		fmt.Fprintln(a.stdout)
		resolved.write(a.stdout)
		more := []string{"--checks", checksPath}
		if interfacePath != "" {
			more = append(more, "--interface", interfacePath)
		}
		fmt.Fprintf(a.stdout, "\nApproval digest: %s\nIf this is what should be built, approve exactly this:\n  %s\n",
			got, a.commandWith(append(more, "--digest", got)...))
		return 3, nil
	}
	if digest != got {
		return 0, fmt.Errorf("the issue, the notes or the skills changed since they were shown (digest now %s); read them again", got)
	}
	branch, base, err := a.base(ctx)
	if err != nil {
		return 0, err
	}
	if _, err := a.fetch(ctx, base); err != nil {
		return 0, err
	}
	var frozen postgres.Job
	if err := resolved.freeze(ctx, a.env.store, &frozen); err != nil {
		return 0, err
	}
	return a.createJob(ctx, jobInputs{criteria: criteria, suite: suite, base: base, branch: branch,
		builderSkills: frozen.BuilderSkills, reviewerSkills: frozen.ReviewerSkills})
}

// quote shows text as a quoted block, each line made safe to print.
func quote(w io.Writer, text string) {
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		fmt.Fprintf(w, "  | %s\n", printable(line))
	}
}

// roleSkills are the skills each role gets for a repository.
type roleSkills struct {
	builder, reviewer postgres.SkillList
}

func resolveRoleSkills(ctx context.Context, s *postgres.Store, repository string) (roleSkills, error) {
	builder, err := s.ResolveSkills(ctx, postgres.RoleBuilder, repository)
	if err != nil {
		return roleSkills{}, err
	}
	reviewer, err := s.ResolveSkills(ctx, postgres.RoleReviewer, repository)
	if err != nil {
		return roleSkills{}, err
	}
	return roleSkills{builder: builder, reviewer: reviewer}, nil
}

// write shows each role's skills by name and short digest.
func (r roleSkills) write(w io.Writer) {
	for _, role := range []struct {
		name string
		list postgres.SkillList
	}{{postgres.RoleBuilder, r.builder}, {postgres.RoleReviewer, r.reviewer}} {
		names := "none"
		if len(role.list) > 0 {
			var each []string
			for _, sk := range role.list {
				each = append(each, fmt.Sprintf("%s (%s)", sk.Name, shortDigest(sk.Digest)))
			}
			names = strings.Join(each, ", ")
		}
		fmt.Fprintf(w, "Skills the %s would get: %s\n", role.name, printable(names))
	}
}

// freeze stores each role's skill list with the job. A role without skills
// leaves its digest empty.
func (r roleSkills) freeze(ctx context.Context, s *postgres.Store, job *postgres.Job) error {
	var err error
	if len(r.builder) > 0 {
		if job.BuilderSkills, err = s.FreezeSkillList(ctx, r.builder); err != nil {
			return err
		}
	}
	if len(r.reviewer) > 0 {
		if job.ReviewerSkills, err = s.FreezeSkillList(ctx, r.reviewer); err != nil {
			return err
		}
	}
	return nil
}

func serveCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := homeFlag(fs)
	workers := fs.Int("workers", 2, "how many jobs run at once")
	once := fs.Bool("once", false, "stop when no job is left instead of waiting for more")
	model := fs.String("model", "gpt-5", "the model Codex CLI uses, unless --builder-model names another")
	builderModel := fs.String("builder-model", "", "the model the builder uses (default: the value of --model)")
	upstream := fs.String("upstream", "https://api.openai.com", "the model API the proxy forwards to")
	perAttempt := fs.Int64("max-requests", 40, "the most model requests one builder attempt may make")
	autoPublish := fs.Bool("auto-publish", false, "push a passing change and open its pull request without waiting for `sprintfoundry publish`.\nPushing runs the repository's own CI on the builder's code, with that CI's secrets")
	requestCap := fs.Int("request-cap", 240, "the most model requests reserved for one repository and criteria, across all jobs")
	maxTokens := fs.Int64("max-output-tokens", 32000, "the most output tokens one model request may ask for")
	repairs := fs.Int("repair-rounds", controller.DefaultRepairRounds, "how many times a failure goes back to the builder")
	fs.Usage = func() {
		fmt.Fprint(stderr, "Usage: sprintfoundry serve [--workers N] [--once]\n\n"+
			"Runs approved jobs: the builder in a sandbox, the checks on each candidate's exact image, then a\n"+
			"branch and a pull request for a passing change. It lists issues labelled \"sprintfoundry\" that\n"+
			"wait for `sprintfoundry approve`. A job survives the controller being stopped or killed.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *builderModel == "" {
		*builderModel = *model
	}
	key, err := modelKey(*upstream)
	if err != nil {
		fmt.Fprintf(stderr, "sprintfoundry: %v\n", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Job reasons and builder output can hold text a terminal would act on.
	say := func(format string, args ...any) { fmt.Fprintln(stdout, printable(fmt.Sprintf(format, args...))) }
	fail := func(err error) int { fmt.Fprintf(stderr, "sprintfoundry: %v\n", err); return 1 }

	token, err := github.TokenFromGH(ctx)
	if err != nil {
		return fail(err)
	}
	client := &github.Client{Token: token}
	env, err := open(ctx, *home, say)
	if err != nil {
		return fail(err)
	}
	defer env.store.Close()
	labels := env.home.Labels()
	say("Building the check runner, proxy and Codex CLI images")
	runnerImage, err := runnerimage.Build(ctx, env.cli, labels)
	if err != nil {
		return fail(err)
	}
	proxyImage, err := runnerimage.BuildProgram(ctx, env.cli, runnerimage.Proxy, labels)
	if err != nil {
		return fail(err)
	}
	agentImage, err := buildCodexImage(ctx, env, labels)
	if err != nil {
		return fail(err)
	}
	var lin *linear.Client
	if os.Getenv(linear.KeyEnv) != "" {
		apiKey, err := linear.KeyFromEnv()
		if err != nil {
			return fail(err)
		}
		lin = &linear.Client{Key: apiKey}
	}
	listWaiting(ctx, env.store, client, lin, say)

	nonce := make([]byte, 3)
	_, _ = rand.Read(nonce)
	w := &controller.Worker{
		Store: env.store, Owner: fmt.Sprintf("serve-%d-%s", os.Getpid(), hex.EncodeToString(nonce)),
		Lease: time.Minute, Concurrency: *workers, Poll: 30 * time.Second, Log: say,
		Prepare: func(ctx context.Context, job postgres.Job, owner string) (controller.JobDeps, controller.JobSettings, error) {
			repo := strings.TrimPrefix(job.Repository, "github.com/")
			if !github.ValidRepo(repo) {
				return controller.JobDeps{}, controller.JobSettings{}, fmt.Errorf("job %s: %s is not a GitHub repository", job.ID, job.Repository)
			}
			storeDir := env.home.Path("repos", repo+".git")
			if err := github.Fetch(ctx, storeDir, repo, job.Base, token); err != nil {
				return controller.JobDeps{}, controller.JobSettings{}, err
			}
			work := env.home.Path("jobs", job.ID)
			if err := os.MkdirAll(work, 0o700); err != nil {
				return controller.JobDeps{}, controller.JobSettings{}, err
			}
			log := func(format string, args ...any) { say("["+job.ID+"] "+format, args...) }
			// The skills frozen with the job; a job approved without any
			// has none. None may hold a secret this job runs with.
			builderSkills, skillBlobs, err := jobBuilderSkills(ctx, env.store, job,
				modelKeySecret(key), ghTokenSecret(token), linearKeySecret())
			if err != nil {
				return controller.JobDeps{}, controller.JobSettings{}, err
			}
			builder := &attemptAgent{env: env, labels: labels, jobID: job.ID, work: work, storeDir: storeDir, parent: job.Base,
				agentImage: agentImage, proxyCfg: containerbox.ProxyConfig{Image: proxyImage, Preset: "openai-responses",
					Upstream: *upstream, Key: key, MaxRequests: *perAttempt, Model: *builderModel, MaxTokens: *maxTokens, TempDir: env.home.Dir},
				model: *builderModel, skills: builderSkills, log: log}
			deps := controller.JobDeps{
				Deps: controller.Deps{Signer: env.signer, Agent: builder, Build: env.build, Now: time.Now, Log: log,
					Evaluate: func(ctx context.Context, req evaluate.Request) (evaluate.Result, error) {
						return evaluate.Run(ctx, env.cli, req)
					}},
				Store: env.store, Journal: env.store, StoreDir: storeDir,
				Forge: &github.Repo{Client: client, Name: repo, Token: token},
			}
			return deps, controller.JobSettings{
				RepairRounds: *repairs, RequestsPerAttempt: int(*perAttempt), RequestCap: *requestCap, MaxAttempts: 2,
				Purpose: signer.PurposeDemo, ImageName: job.Repository, DigestKind: evidence.ImageConfig,
				RunnerImage: runnerImage, NameKey: env.nameKey, Labels: labels, AutoPublish: *autoPublish, SkillBlobs: skillBlobs,
			}, nil
		},
	}
	say("Serving with %d worker(s); stop with Ctrl-C (jobs resume on the next start)", max(*workers, 1))
	if *once {
		err = w.RunUntilIdle(ctx)
	} else {
		err = w.Serve(ctx)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return fail(err)
	}
	return 0
}

// jobBuilderSkills loads the builder skills frozen with a job. A skill that
// holds one of the secrets the job runs with is never given to the builder:
// the job goes to a person, with the kind of secret but never its value.
func jobBuilderSkills(ctx context.Context, store controller.SkillSource, job postgres.Job, secrets ...skillSecret) ([]skills.Skill, map[string]string, error) {
	list, blobs, err := controller.LoadSkills(ctx, store, job.BuilderSkills)
	if err != nil {
		return nil, nil, err
	}
	name, kind, err := skillHoldingSecret(list, secrets...)
	if err != nil {
		return nil, nil, err
	}
	if kind != "" {
		return nil, nil, fmt.Errorf("%w: builder skill %s of job %s holds a secret (%s), so the builder was not started; remove the secret from the skill",
			controller.ErrPermanent, printable(name), job.ID, kind)
	}
	return list, blobs, nil
}

// listWaiting shows labelled issues that have no job yet: GitHub issues of
// registered repositories, and Linear issues when there is a Linear key.
func listWaiting(ctx context.Context, store *postgres.Store, client *github.Client, lin *linear.Client, say func(string, ...any)) {
	jobs, _ := store.Jobs(ctx)
	have := map[string]bool{}
	for _, j := range jobs {
		if j.Source == postgres.SourceLinear {
			have[j.IssueUID] = true
		} else {
			have[fmt.Sprintf("%s#%d", j.Repository, j.Issue)] = true
		}
	}
	regs, err := store.Registrations(ctx)
	if err != nil {
		say("Could not list registered repositories: %v", err)
	}
	for _, r := range regs {
		repo := strings.TrimPrefix(r.Repository, "github.com/")
		issues, err := client.LabeledIssues(ctx, repo, IssueLabel)
		if err != nil {
			say("Could not list issues of %s: %v", repo, err)
			continue
		}
		for _, i := range issues {
			if !have[fmt.Sprintf("%s#%d", r.Repository, i.Number)] {
				say("Waiting for approval: %s#%d %q (sprintfoundry approve --repo %s --issue %d)", repo, i.Number, i.Title, repo, i.Number)
			}
		}
	}
	if lin == nil {
		return
	}
	issues, err := lin.LabeledIssues(ctx, IssueLabel)
	if err != nil {
		say("Could not list Linear issues: %v", err)
		return
	}
	for _, i := range issues {
		if !have[i.ID] {
			say("Waiting for approval: Linear %s %q (sprintfoundry approve --repo OWNER/NAME --linear %s)", i.Identifier, i.Title, i.Identifier)
		}
	}
}

func jobsCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("jobs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := homeFlag(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	env, err := open(ctx, *home, func(string, ...any) {})
	if err != nil {
		fmt.Fprintf(stderr, "sprintfoundry: %v\n", err)
		return 1
	}
	defer env.store.Close()
	jobs, err := env.store.Jobs(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "sprintfoundry: %v\n", err)
		return 1
	}
	if len(jobs) == 0 {
		fmt.Fprintln(stdout, "No jobs.")
	}
	for _, j := range jobs {
		pr := ""
		if j.PullRequest > 0 {
			pr = fmt.Sprintf(" pull request #%d", j.PullRequest)
		}
		issue := strings.TrimPrefix(j.Repository, "github.com/") + j.IssueRef()
		if j.Source == postgres.SourceLinear {
			issue = j.IssueRef() + " on " + strings.TrimPrefix(j.Repository, "github.com/")
		}
		fmt.Fprintln(stdout, printable(fmt.Sprintf("%-24s %s  %s%s  %s", j.ID, issue, j.State, pr, j.Reason)))
	}
	return 0
}

// attemptAgent starts a fresh keyless sandbox network for every builder
// attempt, with the proxy's request budget equal to what the controller
// reserved for that attempt.
type attemptAgent struct {
	env              *environment
	labels           map[string]string
	jobID, work      string
	storeDir, parent string
	agentImage       string
	proxyCfg         containerbox.ProxyConfig
	model            string
	// skills are the job's frozen builder skills, copied into the sandbox
	// for every attempt.
	skills []skills.Skill
	log    func(string, ...any)
}

func (a *attemptAgent) Name() string { return "Codex CLI" }

func (a *attemptAgent) Run(ctx context.Context, _ sandbox.Sandbox, _ string, task agent.Task) (agent.Change, error) {
	nonce := make([]byte, 3)
	if _, err := rand.Read(nonce); err != nil {
		return agent.Change{}, err
	}
	net, err := containerbox.StartNetwork(ctx, a.env.cli, a.jobID+"-"+hex.EncodeToString(nonce), a.proxyCfg, a.labels)
	if err != nil {
		return agent.Change{}, err
	}
	defer net.Close(context.WithoutCancel(ctx))
	script, err := sandboxed.Codex("http://"+net.ProxyHost+":8080/v1", a.model)
	if err != nil {
		return agent.Change{}, err
	}
	builder := &sandboxed.Agent{
		Label:   "Codex CLI",
		Sandbox: &containerbox.Backend{CLI: a.env.cli, Network: net.Internal, Labels: a.labels},
		Spec: sandbox.Spec{Image: a.agentImage, Network: sandbox.NetworkProxyOnly,
			Env: map[string]string{"HOME": "/home/agent", "CODEX_HOME": "/home/agent/.codex"}},
		Guard: sandbox.Guard{WorkspaceRoot: a.work, AllowedEnv: []string{"HOME", "CODEX_HOME"}, Secrets: []string{a.proxyCfg.Key}},
		Store: a.storeDir, Parent: a.parent, Script: script, Skills: a.skills, Log: a.log,
	}
	change, err := builder.Run(ctx, nil, "", task)
	a.log("Model requests forwarded by the proxy for this attempt: %d of at most %d", net.Forwarded(context.WithoutCancel(ctx)), a.proxyCfg.MaxRequests)
	return change, err
}

func buildCodexImage(ctx context.Context, env *environment, labels map[string]string) (string, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o644, Size: int64(len(sandboxed.CodexImageDockerfile))})
	_, _ = tw.Write([]byte(sandboxed.CodexImageDockerfile))
	_ = tw.Close()
	agentLabels := map[string]string{"sprintfoundry.component": "agent"}
	for k, v := range labels {
		agentLabels[k] = v
	}
	return env.cli.BuildTrusted(ctx, &buf, agentLabels)
}

// publishCommand approves pushing a job's passing change. A running `serve`
// then pushes the branch and opens the pull request.
func publishCommand(args []string, stdout, stderr io.Writer) int {
	return jobAction("publish", "Approves pushing a job's passing change and opening its pull request. Pushing runs the\n"+
		"repository's own CI on the change, so look at the commit first. A running `sprintfoundry serve` does the rest.",
		func(ctx context.Context, s *postgres.Store, id string) error { return s.ApprovePublish(ctx, id) },
		"Approved. `sprintfoundry serve` pushes %s and opens its pull request.\n", args, stdout, stderr)
}

// retryCommand queues a job that went to a person because of errors again.
func retryCommand(args []string, stdout, stderr io.Writer) int {
	return jobAction("retry", "Queues a job that stopped because of errors again, for example after an outage. What was\n"+
		"already evaluated is kept, and counts against the same allowance and request cap.",
		func(ctx context.Context, s *postgres.Store, id string) error { return s.Requeue(ctx, id) },
		"Queued %s again. `sprintfoundry serve` takes it up.\n", args, stdout, stderr)
}

func jobAction(name, help string, act func(context.Context, *postgres.Store, string) error, done string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := homeFlag(fs)
	id := fs.String("job", "", "the job (see `sprintfoundry jobs`)")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: sprintfoundry %s --job ID\n\n%s\n\n", name, help)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" || fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	env, err := open(ctx, *home, func(string, ...any) {})
	if err != nil {
		fmt.Fprintf(stderr, "sprintfoundry: %v\n", err)
		return 1
	}
	defer env.store.Close()
	if err := act(ctx, env.store, *id); err != nil {
		fmt.Fprintf(stderr, "sprintfoundry: %s\n", printable(err.Error()))
		return 1
	}
	fmt.Fprintf(stdout, done, printable(*id))
	return 0
}
