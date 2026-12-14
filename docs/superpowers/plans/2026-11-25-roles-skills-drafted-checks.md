# Agent roles, skills per role, and drafted checks: implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Builder and reviewer roles with skills per role (organisation-wide or per repository), and `approve` asking the reviewer to draft the check suite and interface notes, which a person approves and SprintFoundry runs as today.

**Architecture:** A new `internal/skills` package loads, checks and archives skill folders; the store keeps a registry and freezes each job's per-role skill lists. The sandboxed agent copies a role's skills into the sandbox home before the agent starts. A new `internal/agent/reviewer` package runs Codex CLI in a sandbox that reaches only the proxy and a preview of the unchanged application, and returns a draft. `approve` drafts, runs the draft against the base (baseline run), stores it by digest, and the second call approves exactly that draft.

**Tech Stack:** Go 1.26, Postgres (pgx v5), Podman/Docker via `internal/container`, Codex CLI 0.171.0 in the agent image, the existing check runner.

**Spec:** `docs/design/0011-roles-skills-and-drafted-checks.md` (approved 25 November 2026). Builds on 0003, 0006, 0009, 0010.

## Global Constraints

- Go commands in a worktree need `GOFLAGS=-buildvcs=false`; Postgres tests need `SPRINTFOUNDRY_TEST_DATABASE_URL`; container tests need `make runner` first.
- No new module dependencies.
- Skill limits: at most 5 MB per skill (sum of file sizes) and 50 files; no symlinks, devices or paths outside the folder; text files valid UTF-8 without `textsafe.Hidden` characters; `SKILL.md` front matter with non-empty `name` (matching `^[a-z0-9][a-z0-9-]{0,63}$`) and `description`.
- Skills are injected into both `/home/agent/.agents/skills/<name>/` and `/home/agent/.codex/skills/<name>/` (the Codex docs name both user-level paths; copying to both removes the guess the design left open).
- The builder never receives checks, the run spec, keys or reviewer output other than the approved interface notes. The reviewer never receives code (base or candidate), builder skills or keys.
- Only the frozen suite run by the check runner can pass a change.
- Evaluation allowance and request cap are keyed by repository and the digest of the issue text alone (`issue_digest`); drafting, redrafting and builder attempts share the cap.
- Interface notes and the reviewer's rationale are cleaned with `controller.CleanDescription` rules before they are shown or stored.
- Commits are signed; commit messages end with the `Co-Authored-By` line; English, no em dashes in docs.

## Review Focus

1. An edited draft whose `baseline` fields were removed by the person: it must be treated as hand-written (no baseline run) and still approve. Test in Task 8.
2. The target branch moves between the two `approve` calls: the job must be built on the stored base commit, not the new head. Test in Task 8.
3. A reviewer draft that names an actor the run spec does not define, or a non-local path: refused at parse with a message the person can act on, no job created. Test in Task 7.
4. A job created before this change (no `issue_digest`, no skill lists): it must keep running, with allowance and cap keyed by its criteria digest and no skills injected. Test in Task 2.
5. Repeated `--redraft` calls: each reserves reviewer requests against the shared cap and is refused once the cap is used, before any model call. Test in Task 8.

---

### Task 1: Skill folders: load, check, archive

**Files:**
- Create: `internal/skills/skills.go`, `internal/skills/skills_test.go`

**Interfaces:**
- Produces:
  - `type Skill struct { Name, Description string; Archive []byte; Digest string }` (`Digest` is `sha256:<hex>` of `Archive`).
  - `func Load(dir string) (Skill, error)` reads a folder, applies every Global Constraints rule, and builds a deterministic tar (entries sorted by path, mode 0644 or 0755 kept from the executable bit, uid/gid 0, zero mtime, no names outside `<name>/`).
  - `func FromArchive(data []byte) (Skill, error)` re-checks an archive read back from the store.
  - `func (s Skill) Contains(secret string) bool` true when any file holds the secret (empty secret is false).
  - `func (s Skill) FileBlobs() ([]string, error)` Git blob IDs (`git hash-object` format, SHA-1) of every file, for Task 5.
  - `var ErrInvalid = errors.New("skills: invalid skill")`.

- [ ] **Step 1: Write the failing tests** `TestLoadAcceptsAWellFormedSkill` (name, description, two files, `Digest` stable across two `Load` calls and across file mtime changes), `TestLoadRefuses` (table: no `SKILL.md`; missing `name`; name `Bad Name`; symlink; file of 5 MB + 1 byte; 51 files; invalid UTF-8 in `.md`; `‮` in `SKILL.md`; each `errors.Is(err, ErrInvalid)`), `TestArchiveRoundTrip` (`FromArchive(Load(dir).Archive)` equals the loaded skill), `TestContainsFindsASecret`, `TestFileBlobsMatchGit` (compare with `git hash-object` on the same files).
- [ ] **Step 2: Run** `go test ./internal/skills/` and see it fail to compile.
- [ ] **Step 3: Implement** the API above in `internal/skills/skills.go`. Front matter is the YAML between the first two `---` lines of `SKILL.md`, parsed with `go.yaml.in/yaml/v3` (already a dependency).
- [ ] **Step 4: Run** `go test -race ./internal/skills/` and see PASS.
- [ ] **Step 5: Commit** `skills: load, check and archive skill folders`.

### Task 2: Store: skill registry, frozen skill lists, issue-text budget key

**Files:**
- Modify: `internal/store/postgres/schema.sql`, `internal/store/postgres/jobs.go`
- Create: `internal/store/postgres/skills.go`, `internal/store/postgres/skills_test.go`
- Test: `internal/store/postgres/jobs_test.go`

**Interfaces:**
- Consumes: `skills.Skill` (Task 1).
- Produces:
  - Schema: `sf_skills (role text, repository text NOT NULL DEFAULT '', name text, digest text REFERENCES sf_inputs(digest), added_at timestamptz, PRIMARY KEY (role, repository, name))`; `sf_jobs` gains `issue_digest text NOT NULL DEFAULT ''`, `builder_skills text NOT NULL DEFAULT ''`, `reviewer_skills text NOT NULL DEFAULT ''` (digests of frozen skill lists, empty for none).
  - `const RoleBuilder = "builder"; const RoleReviewer = "reviewer"`.
  - `type SkillRef struct { Name, Digest string }` and `type SkillList []SkillRef` with `func (l SkillList) Digest() string` (sha256 of its sorted JSON).
  - `func (s *Store) PutSkill(ctx, role, repository string, sk skills.Skill) error` (archive stored as input kind `skill`; replaces by name).
  - `func (s *Store) RemoveSkill(ctx, role, repository, name string) error` (`ErrNotFound` when absent).
  - `func (s *Store) RegisteredSkills(ctx) ([]RegisteredSkill, error)` with `RegisteredSkill{Role, Repository, Name, Digest string; AddedAt time.Time}`.
  - `func (s *Store) ResolveSkills(ctx, role, repository string) (SkillList, error)`: organisation skills of the role, then the repository's, a repository skill replacing an organisation skill of the same name; sorted by name.
  - `func (s *Store) FreezeSkillList(ctx, l SkillList) (string, error)` stores the list as input kind `skill-list`, returns its digest; `func (s *Store) SkillList(ctx, digest string) (SkillList, error)`; `func (s *Store) SkillArchive(ctx, digest string) (skills.Skill, error)` (via `skills.FromArchive`).
  - `Job` gains `IssueDigest, BuilderSkills, ReviewerSkills string`; `CreateJob` stores them; `StartRound` and `BeginAttempt` key `sf_evaluations` and `sf_spend` by `issue_digest` when non-empty, else `criteria_digest`.
  - `func (s *Store) ReserveRequests(ctx, repository, budgetDigest string, requests, cap int) error` (the same `sf_spend` row and `ErrRequestCapUsed` as `BeginAttempt`), for drafting.

- [ ] **Step 1: Write the failing tests** `TestSkillsResolveRepositoryOverOrganisation` (org `a`,`b`; repo `b'`,`c` → `a`,`b'`,`c`; other repository → `a`,`b`), `TestRemoveSkill`, `TestFrozenSkillListIsStableAndReadBack`, `TestAllowanceAndCapAreKeyedByIssueDigest` (two jobs with different criteria digests but the same issue digest share `sf_evaluations` and `sf_spend`), `TestAJobWithoutIssueDigestKeepsItsCriteriaKey` (Review Focus 4), `TestDraftingAndBuildingShareTheRequestCap` (`ReserveRequests` then `BeginAttempt` beyond the cap → `ErrRequestCapUsed`).
- [ ] **Step 2: Run** the store tests; see them fail.
- [ ] **Step 3: Implement** the schema (all `ADD COLUMN IF NOT EXISTS` / `CREATE TABLE IF NOT EXISTS`) and the functions above.
- [ ] **Step 4: Run** `go test -race ./internal/store/postgres/` (also `TestAnOlderJobTableIsUpgraded` still passes) and see PASS.
- [ ] **Step 5: Commit** `store: skill registry, frozen skill lists, allowance keyed by issue text`.

### Task 3: `sprintfoundry skills add | list | remove`

**Files:**
- Create: `cmd/sprintfoundry/skills.go`, `cmd/sprintfoundry/skills_test.go`
- Modify: `cmd/sprintfoundry/main.go` (dispatch and usage)

**Interfaces:**
- Consumes: Tasks 1 and 2.
- Produces: `func skillsCommand(args []string, stdout, stderr io.Writer) int` with subcommands:
  - `add --role builder|reviewer [--repo OWNER/NAME] (--from DIR | --from URL --path P --commit SHA)`; a Git source is fetched with `github.Fetch`-style plumbing into a temporary bare repository at exactly `--commit` (40 hex), then `git archive` of `--path` into a temp dir and `skills.Load`.
  - `list` prints role, scope (`all repositories` or the repository), name, digest prefix, through `printable`.
  - `remove --role R [--repo R] --name N`.
- Refusals in `add`: a skill that `Contains` the value of `OPENAI_API_KEY`, `LINEAR_API_KEY` or the `gh auth token` (each only when set). For `--role builder`, print before storing: `Builder skills are read by the builder. Do not put checks, expected values or secrets in them.`

- [ ] **Step 1: Write the failing tests** `TestSkillsAddListRemove` (local folder, org and repo scope, list output, remove), `TestSkillsAddRefusesASkillHoldingAKey` (`t.Setenv("LINEAR_API_KEY", "lin_api_x")`, skill file contains it → exit 1, nothing stored), `TestSkillsAddWarnsForBuilderSkills`, `TestSkillsAddFromGitPinsTheCommit` (local bare repo with two commits; `--commit` of the first; the stored archive has the first commit's text).
- [ ] **Step 2: Run** and see them fail.
- [ ] **Step 3: Implement** `skillsCommand`.
- [ ] **Step 4: Run** `go test -race -run Skills ./cmd/sprintfoundry/` and see PASS.
- [ ] **Step 5: Commit** `cli: register skills per role and repository`.

### Task 4: Inject a role's skills into its sandbox

**Files:**
- Modify: `internal/agent/sandboxed/sandboxed.go`
- Test: `internal/agent/sandboxed/sandboxed_test.go`

**Interfaces:**
- Consumes: `skills.Skill`.
- Produces: `sandboxed.Agent` gains `Skills []skills.Skill`; `func SkillsTar(sk []skills.Skill) (*bytes.Buffer, error)` builds one tar with every skill under both `.agents/skills/` and `.codex/skills/`; `Run` copies it to `/home/agent` with `CopyIn` before the agent starts, after the repository is prepared.

- [ ] **Step 1: Write the failing test** `TestSkillsAreInTheHomeAndNeverInThePatch` (container test with the stub script: `test -f /home/agent/.agents/skills/demo/SKILL.md && test -f /home/agent/.codex/skills/demo/SKILL.md`, then edits `app.py`; assert the patch names neither path nor the skill text).
- [ ] **Step 2: Run** `go test -run SkillsAreInTheHome ./internal/agent/sandboxed/` and see it fail.
- [ ] **Step 3: Implement** the field, `SkillsTar` and the copy.
- [ ] **Step 4: Run** the package tests with containers and see PASS.
- [ ] **Step 5: Commit** `sandboxed: copy the role's skills into the sandbox home`.

### Task 5: Freeze builder skills per job, inject them, guard against copies, record them in evidence

**Files:**
- Modify: `cmd/sprintfoundry/jobs.go` (`approveCommand` freezes both roles' lists for every approval, including `--checks`; `serve`'s `attemptAgent` loads the job's builder skills), `internal/controller/job.go` (passing change that adds a skill file goes to a person), `internal/controller/ciconfig.go` or a new `internal/controller/skillcopy.go`, `internal/evidence/evidence.go`
- Test: `internal/controller/skillcopy_test.go`, `internal/evidence/evidence_test.go`, `internal/controller/recovery_test.go`

**Interfaces:**
- Consumes: Tasks 2 and 4.
- Produces:
  - `controller.JobSettings` gains `SkillBlobs map[string]string` (blob ID to skill file path); `func skillCopies(ctx, store, base, commit string, blobs map[string]string) ([]string, error)` returns added files whose blob is in the map. A passing round with any goes to `NeedsOwner`: `the checks passed, but the change adds files copied from the builder's skills %q; nothing was pushed, and a person must review commit %s`.
  - `serve` gains `--builder-model` (default: the value of `--model`, which stays for compatibility); `approve` takes `--reviewer-model` (Task 8). Neither is stored with the job.
  - `evidence.Evaluation` gains `BuilderSkills string`; when non-empty, a `ResourceDescriptor{Name: "builder-skills", Digest: {"sha256": ...}}` is added after `run-spec`.

- [ ] **Step 1: Write the failing tests** `TestAChangeThatCopiesASkillFileGoesToAPerson` (real git store as in `ciconfig_test.go`), `TestEvidenceNamesTheBuilderSkills` and `TestEvidenceWithoutSkillsIsUnchanged` (statement bytes equal to today's for an empty value), and extend `TestRecoveryAfterAKillAtEveryStep`'s setup with one builder skill on job-11 to assert the passing run is unchanged.
- [ ] **Step 2: Run** and see them fail.
- [ ] **Step 3: Implement** freezing in `approveCommand` (`ResolveSkills` for each role, `FreezeSkillList`, set `Job.BuilderSkills`, `Job.ReviewerSkills`, `Job.IssueDigest = postgres.Digest(issue text as frozen)`), loading in `serve`'s `Prepare` (`SkillList` then `SkillArchive` for each, `FileBlobs` into `SkillBlobs`), the copy guard after `sensitivePaths`, and the evidence field.
- [ ] **Step 4: Run** `go test -race ./internal/controller/ ./internal/evidence/ ./cmd/sprintfoundry/` and see PASS.
- [ ] **Step 5: Commit** `jobs: freeze each role's skills, inject the builder's, record them in evidence`.

### Task 6: Draft metadata in the check format and the baseline run

**Files:**
- Create: `internal/checks/draft.go`, `internal/checks/draft_test.go`, `internal/evaluate/baseline.go`, `internal/evaluate/baseline_test.go`

**Interfaces:**
- Produces:
  - `type Baseline string` with `BaselineFails = "fails"`, `BaselinePasses = "passes"`.
  - `func ParseDraft(data []byte) (Suite, map[string]Baseline, error)` accepts `baseline:` on any check (and nothing else new), returns the suite with it stripped (so `Suite.Digest()` matches the same YAML without the field) and the per-check map; `ParseDraft` on a suite without any `baseline` returns an empty map.
  - `type BaselineResult struct { ID, Criterion string; Want Baseline; Got Outcome; Flag string }` where `Flag` is empty when `Want` and `Got` agree, `"passes on the unchanged application"`, `"fails on the unchanged application"` or `"inconclusive on the unchanged application"`.
  - `func CompareBaseline(r Report, want map[string]Baseline) []BaselineResult` (sorted by suite order).
  - `func evaluate.Baseline(ctx, cli, req Request) (checks.Report, error)` runs `Run` with the base image as candidate and returns only the report (no evidence).

- [ ] **Step 1: Write the failing tests** `TestParseDraftStripsBaseline` (digest equal to the same YAML without the field), `TestParseDraftRefusesAnUnknownBaseline` (`baseline: maybe`), `TestCompareBaselineFlags` (table over pass/fail/inconclusive × want), and container test `TestBaselineAgainstTheDemoBase` (demo base image: `export-owner` with `baseline: fails` is not flagged; `page-still-works` with `baseline: passes` is not flagged; the same check marked the other way is flagged).
- [ ] **Step 2: Run** and see them fail.
- [ ] **Step 3: Implement** the functions.
- [ ] **Step 4: Run** `go test -race ./internal/checks/ ./internal/evaluate/` and see PASS.
- [ ] **Step 5: Commit** `checks: draft baselines, and a baseline run against the unchanged application`.

### Task 7: The reviewer agent

**Files:**
- Create: `internal/agent/reviewer/reviewer.go`, `internal/agent/reviewer/task.go`, `internal/agent/reviewer/reviewer_test.go`
- Modify: `internal/agent/sandboxed/sandboxed.go` (export the bundle-free sandbox helpers the reviewer reuses: `tarOf`, `tail`, output reading), `internal/sandbox/containerbox/containerbox.go` (`func (n *Network) Attach(ctx, container string) error` connects a running container to the internal network)

**Interfaces:**
- Consumes: `skills.Skill`, `containerbox.Network`, `sandbox.Sandbox`, `checks.ParseDraft`, `runspec.Spec`.
- Produces:
  - `type Task struct { IssueText string; Actors map[string]map[string]string; PreviewURL string; PreviousDraft *Draft; Note string }`.
  - `type Draft struct { Suite []byte; Interface, Rationale string }`.
  - `type Agent struct { Label string; Sandbox sandbox.Sandbox; Spec sandbox.Spec; Guard sandbox.Guard; Script string; Skills []skills.Skill; Timeout time.Duration; Log func(string, ...any) }` and `func (a *Agent) Draft(ctx, t Task) (Draft, error)`: no repository bundle; `/sf/task.md` from `TaskText(t)`; skills copied as in Task 4; reads `/workspace/checks.yaml`, `/workspace/interface.md`, `/workspace/rationale.md` with the same regular-file, no-symlink, size-bounded read as the builder's description (suite at most 256 KB, the others 64 KB each); a missing `checks.yaml` is an error.
  - `func TaskText(t Task) string`: the issue; the actors by name with their headers; the preview URL; the check format reference (kinds and expectations from design 0003, one example per kind, and `baseline: fails|passes` on every check); the rules: no code is available, use the preview to find routes and data, mark baselines, holdouts allowed, interface notes only for contract facts the builder needs (routes, statuses, content types, control names) and never holdouts or expected body text the issue does not state; when `PreviousDraft` is set, the earlier draft and the person's note.
  - `func Validate(s checks.Suite, spec runspec.Spec) error`: every actor in the suite exists in the run spec (Review Focus 3); `checks.Parse` already enforces local paths.
  - The agent image gets `curl`: `sandboxed.CodexImageDockerfile` adds `curl` to its `apt-get install` line.

- [ ] **Step 1: Write the failing tests** `TestTaskTextHasTheFormatAndNoCode`, `TestTaskTextCarriesTheEarlierDraftAndNote`, `TestValidateRefusesAnUnknownActor`, and container test `TestTheReviewerDraftsAgainstThePreview` (stub script: `curl -fsS $PREVIEW/invoices` succeeds, `curl` to any other host fails, writes the three files; assert the returned draft and that `/workspace/repo` does not exist).
- [ ] **Step 2: Run** and see them fail.
- [ ] **Step 3: Implement** the package, `Network.Attach` and the image change.
- [ ] **Step 4: Run** `go test -race ./internal/agent/... ./internal/sandbox/...` with containers and see PASS.
- [ ] **Step 5: Commit** `reviewer: draft checks and interface notes against the unchanged application`.

### Task 8: `approve` drafts, shows, and approves exactly the stored draft

**Files:**
- Modify: `cmd/sprintfoundry/jobs.go` (`approveCommand`), `internal/store/postgres/schema.sql`, `internal/store/postgres/drafts.go` (new)
- Create: `cmd/sprintfoundry/draft.go`, `cmd/sprintfoundry/draft_test.go`, `internal/store/postgres/drafts_test.go`

**Interfaces:**
- Consumes: everything above.
- Produces:
  - Schema `sf_drafts (digest text PRIMARY KEY, repository text, source text, issue_ref text, issue_digest text, base text, base_branch text, criteria_digest text, suite_digest text, interface text, rationale text, builder_skills text, reviewer_skills text, baseline jsonb, created_at timestamptz)`; `func (s *Store) PutDraft(ctx, d Draft) error`, `func (s *Store) GetDraft(ctx, digest string) (Draft, error)`.
  - The approval digest is `postgres.Digest` of the JSON of `{issue_digest, interface digest, suite digest, builder_skills, reviewer_skills, base}`; `criteria = issue text + "\n## Interface notes\n\n" + notes + "\n"` when notes are non-empty, else the issue text alone.
  - New flags: `--reviewer-model` (default `gpt-5`), `--redraft NOTE`, `--interface FILE`, `--upstream`, `--max-requests` (reviewer budget per draft, default 40), `--request-cap` (default 240), as in `serve`.
  - `var draftWith = func(ctx, env, ...) (reviewer.Draft, error)` package variable, so tests replace the reviewer.
  - Flow without `--checks`: freeze issue text and `issue_digest`; resolve base; `ReserveRequests` (refused before any model call when the cap is used: Review Focus 5); build the base with `env.build`; start the preview; `draftWith`; `checks.ParseDraft` and `reviewer.Validate`; `evaluate.Baseline`; `CompareBaseline`; clean notes and rationale; `PutDraft`; print the screen (issue text, notes, each check with criterion, holdout mark, want, got and flag, rationale, skills per role, the approval digest and the exact approve command); exit 3.
  - `--checks F [--interface F]`: when `ParseDraft` finds baselines, run the baseline and show the screen as above; otherwise approve as today (Review Focus 1).
  - `--digest D`: `GetDraft(D)`; refuse when absent; create the job with the draft's base commit (Review Focus 2), `IssueDigest`, skill lists, suite and criteria from the draft.

- [ ] **Step 1: Write the failing tests** `TestDraftRoundTrip` (store), and CLI tests with a fake `draftWith` and a test database: `TestApproveDraftsAndApprovesExactlyTheStoredDraft`, `TestApproveBuildsOnTheDraftsBaseCommit` (branch moved after the first call), `TestAnEditedDraftWithoutBaselinesApprovesLikeAHandWrittenSuite`, `TestRedraftIsRefusedOnceTheCapIsUsed` (fake reviewer never called after refusal), `TestTheBuilderSeesTheNotesButNotTheChecks` (job criteria contain the notes, not any check field).
- [ ] **Step 2: Run** and see them fail.
- [ ] **Step 3: Implement** the store functions, the flow and the screen.
- [ ] **Step 4: Run** `go test -race ./cmd/sprintfoundry/ ./internal/store/postgres/` and see PASS.
- [ ] **Step 5: Commit** `approve: the reviewer drafts the checks and notes; a person approves the stored draft`.

### Task 9: Docs, behaviour spec, end-to-end check

**Files:**
- Modify: `README.md` (roles, skills, drafting), `docs/spec/behaviour.md` (one row per rule with its test names from Tasks 1 to 8), `docs/design/0011-roles-skills-and-drafted-checks.md` (status: built in milestone 5, and the two-path skill decision)

- [ ] **Step 1:** Write the docs.
- [ ] **Step 2: Run** the whole suite: `make runner && go test -race -count=1 ./...` with Postgres and a container runtime; every package passes.
- [ ] **Step 3: Run** the demo issue end to end with the stub reviewer and stub builder (`TestApproveDraftsAndApprovesExactlyTheStoredDraft` drives it), and record the result in the pull request.
- [ ] **Step 4: Commit** `docs: roles, skills and drafted checks (design 0011)`.
