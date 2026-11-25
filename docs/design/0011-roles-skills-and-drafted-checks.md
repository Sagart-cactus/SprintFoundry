# 0011: Agent roles, skills per role, and checks a reviewer drafts

Status: proposed on 25 November 2026, built in milestone 5 (`internal/skills`, `internal/agent/reviewer`, `cmd/sprintfoundry/skills.go`, `cmd/sprintfoundry/draft.go`).

## Intent

SprintFoundry has one agent today, the builder (Codex CLI in a keyless sandbox). Two things are missing:

1. **Roles.** A second agent, the reviewer, with its own job and its own instructions. The builder writes code. The reviewer works out how to tell whether the issue's goal is met, without looking at the builder's code.
2. **Skills per role.** The owner wants to give each role skills (folders with a `SKILL.md` and optional scripts): coding skills to the builder, review skills to the reviewer, and organisation or project skills such as a company's conventions (what lives in which repository, what to use and what not to use) to whichever role needs them.

The reviewer's first job is the slowest step today: a person writes a check suite (`checks.yaml`) for every issue. With Linear intake (0010) that step does not scale.

## Goals

- Two roles, `builder` and `reviewer`, each with its own skills, its own model setting and its own sandbox rules.
- SprintFoundry injects skills. The operator registers skill folders once, attaches each to a role, for every repository (organisation skills) or for one repository (project skills).
- The reviewer drafts the check suite and the interface notes from the issue, before any candidate exists. A person approves issue text, notes and checks together, in the existing two-step approval. The approved suite is frozen and run by the check runner exactly as today.
- Each job records which skills each role used, by digest, so a run can be traced.

## Non-goals (this milestone)

- **The reviewer judging candidates.** Option 3 left room for the reviewer to also explore each candidate as an extra, advisory signal. That is a later milestone: the candidate is builder-written software, so its output can prompt-inject the reviewer, and that needs its own design.
- **A code-review role.** Code quality stays with the builder's own skills, the protected-path checks, the repository's CI and a person reviewing the pull request. A read-only role that only comments could come later.
- **Branch, commit and pull request conventions as skills.** The builder never creates branches, commits or pull requests; SprintFoundry does. Organisation rules such as branch names from Linear, signed commits or a PR template are controller settings, a separate change. A skill can still tell the builder how to write the pull request text (0010).
- **Agents other than Codex CLI.** Both roles run Codex CLI now. Roles are written so another CLI could fill one later.

## Anti-goals (a failure even if it works)

- The builder learns the checks: through a skill, the interface notes, the reviewer's output, or feedback.
- A candidate influences its own checks. Checks are written before any candidate exists, from the issue and the unchanged application only.
- An agent's judgment passes a change. Only the frozen suite, run by the check runner, can pass a change.
- Skills reach the code. Skills are never in the builder's patch and never in the repository unless a person put them there.
- A skill or a draft carries a secret. The model key stays with the proxy; the `gh` token and the Linear key stay with the controller.

## Constraints from earlier decisions

- 0003: checks are declarative data, frozen and hashed before the first build; the builder never sees them; feedback is criterion and symptom only. 0003 rejected a model writing checks after seeing the built app, and checks that guess routes. Its consequences already allow an agent to draft checks "in a session that never sees the code", with the requester approving them.
- 0006: sandboxes reach nothing but the model proxy, which holds the key and a request budget.
- 0009: every step is recorded or safe to repeat; model requests are reserved against a cap per repository and criteria before an agent starts.
- 0010: issue text is frozen with a two-step digest approval; untrusted agent text is cleaned before people or GitHub see it.

## Approaches considered

1. **Checks stay in SprintFoundry, written by a person** (today). Deterministic, cannot be argued with, evidence is meaningful. But a person writes every suite, and it covers only what they thought of.
2. **Checks live in the reviewer**, which uses the running candidate and decides. No suite to write, explores freely, can judge fuzzy goals. But the candidate's output can prompt-inject the reviewer, the same candidate can pass one run and fail the next, the release check cannot repeat the judgment on the merged commit, and every round costs model calls.
3. **The reviewer writes, SprintFoundry runs** (chosen by the owner, with a person approving the draft). The reviewer drafts the suite from the issue against the unchanged application, before any candidate exists; a person approves it; SprintFoundry freezes it and the check runner gates every round as today.

## Design

### Roles

A role is: an agent program (Codex CLI for both), a model, a request budget per attempt, a skill set, what the agent is given, and where its sandbox may connect.

| | Builder | Reviewer |
|---|---|---|
| Is given | repository snapshot (parent tree, no history), criteria with interface notes, feedback, previous patch | issue text, the unchanged application running as a preview, actor names and their test headers from the run spec, the check-suite format, earlier drafts and the person's notes when redrafting |
| Never gets | checks, run spec, keys | any code (base or candidate), keys, other jobs' checks |
| Network | model proxy only | model proxy and the preview of the unchanged application |
| Hands back | patch, tested tree, pull request text (0010) | a draft suite, interface notes, and a short rationale |
| Skills | builder skill set | reviewer skill set |

The reviewer does not read the base code: the owner wants it to judge the issue's goal, not code, and a black-box view of the running application is enough to find existing routes, pages and data. The base application is the merged, trusted version, never a candidate.

The reviewer's model is chosen by `approve --reviewer-model` (drafting only happens there); the builder's by `serve --builder-model`, as `--model` today. Neither is frozen with the job: a model choice changes cost and quality, not what is checked.

### Skills

**Registering.** The operator registers a skill with SprintFoundry, never through the repository:

```
sprintfoundry skills add --role builder --from ./skills/honest-conventions            # every repository
sprintfoundry skills add --role reviewer --repo owner/app --from ./skills/api-testing   # one repository
sprintfoundry skills add --role builder --from https://github.com/org/skills --path go-style --commit <sha>
sprintfoundry skills list
sprintfoundry skills remove --role builder --name honest-conventions [--repo owner/app]
```

A skill is a folder with a `SKILL.md` whose front matter has `name` and `description`, plus optional files. SprintFoundry reads it once, checks it, and stores it as one input by digest (a deterministic archive of the folder), like the check suite. A Git source is fetched at the given commit with the operator's login and stored the same way; it is never fetched again behind the operator's back. Registering the same name again replaces it for future jobs only.

Checks on registration: the `SKILL.md` front matter is valid; names are unique per role and scope; no symlinks, devices or paths outside the folder; at most 5 MB per skill and 50 files; text files are valid UTF-8 without the hidden characters `approve` refuses. Executable scripts are allowed: they run inside the sandbox, which reaches nothing but the proxy.

**Which skills a job gets.** At approval, SprintFoundry resolves each role's skills: the organisation skills of that role, then the repository's, a repository skill replacing an organisation skill of the same name. The resolved list (name and digest per skill) is frozen with the job. A change to the registry later does not change a running job; restarting a job uses the frozen list.

**Injecting.** For every attempt, SprintFoundry copies the role's frozen skills into the sandbox's home directory, where Codex reads user-level skills, before the agent starts. They are outside the repository checkout, so they are never part of the patch. Skills the repository itself carries (under `.agents/skills`) stay visible to the builder, as today, because they are part of the code; they never reach the reviewer, which gets no code.

**What the builder must never see.** Builder skills are the operator's text and are visible to the builder, so they must not carry checks or secrets. SprintFoundry cannot tell in general whether a skill gives away a check (matching expected values would flag ordinary strings such as "/invoices"), so it does not try: `skills add --role builder` says plainly that the builder reads everything in the skill, and the reviewer, which drafts the checks, never sees builder skills. What SprintFoundry does enforce:

- at registration, and again before a skill reaches a sandbox, a skill that contains the value of the model key, the `gh` token or the Linear key is refused;
- a builder patch that adds a file identical (by Git blob) to a file of one of the job's skills goes to a person, like a protected path, so a skill does not end up in the code without someone deciding it should.

### Drafting checks

**Flow.** `approve` without `--checks` asks the reviewer to draft:

1. SprintFoundry reads the issue (GitHub or Linear) and freezes its text as today, and resolves the base commit of the target branch.
2. It builds the unchanged application at that base commit and starts it as a preview, as evaluation does, on the reviewer's internal network.
3. It reserves the reviewer's requests against the cap for this repository and criteria, starts the reviewer with the issue text, the actors, the suite format and the reviewer skills, and lets it use the preview.
4. The reviewer writes `/workspace/checks.yaml`, `/workspace/interface.md` and `/workspace/rationale.md` outside any code.
5. SprintFoundry parses the suite with the existing parser. Anything it cannot parse is shown to the person as an error, and nothing is approved.
6. **Baseline run.** The check runner runs the draft against the unchanged application. Each drafted check carries `baseline: fails` (it tests new behaviour, so it must fail on the base) or `baseline: passes` (it guards existing behaviour, so it must pass). A check whose baseline result differs, or is inconclusive, is flagged, never silently dropped. Flags do not block approval: the person has seen them and decides. `baseline` is draft metadata: it is stripped before the suite is frozen, so it changes nothing in evidence or grading. Any suite with `baseline` fields gets the baseline run, which covers a draft the person edited; a suite written by hand without them is approved as today, without a base build.
7. The interface notes and rationale are cleaned like pull request text (0010) and shown with everything else.

**What the person sees.** One screen, in the terminal:

- the issue text as it would be frozen,
- the interface notes the builder will be given,
- every drafted check with its criterion, its baseline expectation and the baseline result,
- the reviewer's rationale,
- the skills each role will get, by name and digest,
- one digest covering the repository, the issue, issue text, notes, suite, run spec, skill lists, base branch and base commit, and the command that approves exactly that.

**What the person can do.**

- Approve: `approve ... --digest D`. Text, notes, suite, skills and the base commit are frozen together; the job is built on that base commit, not on wherever the branch has moved since. The builder's criteria are the issue text followed by the interface notes.
- Edit: the draft is also written to a file; the person edits it and approves with `--checks edited.yaml` (and `--interface edited.md`). The baseline run repeats on the edited suite and a new digest is shown.
- Redraft: `approve ... --redraft "note"` asks the reviewer again, with the earlier draft and the note. Each draft costs model requests and counts against the same cap.
- Write the suite themself, as today: `--checks F` skips the reviewer entirely.

A draft is stored by its digest when it is shown, so the second `approve` call approves the stored draft; the reviewer is never asked again to reproduce it.

**Interface notes.** A check must name a route, a status, a button by role and name. If the issue does not say, the builder cannot know them, and good candidates would fail (the reason 0003 rejected guessed routes). The notes state those contract facts in plain words ("The export is served at `GET /invoices/export.csv` as `text/csv`"), never the checks' expected values beyond what the issue already implies, and never holdout checks. The person approves them; they become part of the criteria, so the builder sees them and the criteria digest covers them.

**Holdouts.** The reviewer may mark checks `holdout: true`. The person sees which ones. Holdout checks are never reflected in the interface notes.

### Records and limits

- A job records, beside its criteria, suite and run spec digests: the interface notes (inside the criteria), and per role the frozen skill list digest.
- Evidence (0004) gains the builder's skill list digest, so a signed result says which skills shaped the candidate. Grading and the release gate are unchanged.
- **One pool per issue text.** The evaluation allowance and the model request cap are counted per repository and digest of the issue text alone, not of the criteria with notes. Drafting, redrafting and every builder attempt draw on the same request cap, and editing the interface notes does not give the builder a fresh allowance (0003: one attempt and two repairs per criteria, ever). The job's criteria digest (text with notes) still names what the builder was given, in the job and in evidence. A job therefore records both digests; `StartRound`, `BeginAttempt`, the job ID and job uniqueness use the issue-text digest.
- Drafting is not part of a durable job: it happens in `approve`, with a person present. A crash loses only the draft in progress.

## What is left to the builder of this design

- The exact home-directory path Codex 0.171.0 reads user skills from (the docs mention both `~/.agents/skills` and `~/.codex/skills`), proven by a test in which Codex lists an injected skill.
- How the reviewer's sandbox reaches the preview: the preview joins the reviewer's internal network, or the reviewer joins the evaluation network; either way nothing else is reachable.
- The reviewer's prompt, written like `TaskText`: the issue, the format reference with examples, the actors, the rules (no code, mark baselines, holdouts allowed, notes only for contract facts).
- The deterministic archive format for skills and its digest.
- Storage: a skills registry table and per-job skill lists, following 0005 and 0009.
- How browser checks are drafted: the reviewer can fetch pages over HTTP; the check runner's headless browser reports what is visible during the baseline run, which is how a drafted browser check is validated.

## Decisions made while building

- **Skills are copied to both paths.** The Codex docs name both `~/.agents/skills` and `~/.codex/skills` as places it reads user skills, and the version SprintFoundry pins does not make clear which one wins. SprintFoundry copies each frozen skill to both, under the sandbox's home directory, before the agent starts. The cost is one more copy of a small folder. The gain is that a change in which path Codex reads cannot silently drop a role's skills. Neither path is inside the repository checkout, so neither can reach the patch.
- **A skill is a folder with no Git data.** A skill that holds a `.git` entry is refused, because a nested repository could carry history the operator never looked at.
- **A skill that holds a key or token is refused** at registration, whichever role it is for.
- **Skills are checked for secrets again where the secrets are known.** `skills add` can only check the secrets its own shell has; it names each one it could not check (a key that is not set, or no `gh` login) and registers the skill. `serve` checks the job's builder skills against the model key the proxy uses, its `gh` token and the Linear key (trimmed) when set, before the builder starts; a match sends the job to a person. `approve` checks the reviewer skills against the same secrets before a draft reserves requests or builds anything; a match stops the draft. Every message names the kind of secret, never its value.
- **The approval digest names the issue and the branch.** It covers the repository, the issue (a GitHub issue by its number, a Linear issue by Linear's own ID) and the target branch, besides the text, notes, suite, run spec, skill lists and base commit. Two issues with the same text, or one commit on two branches, are then different drafts, and a stored draft always holds the branch its screen showed: storing a digest again replaces the whole row. The second call finds the draft by its digest and accepts a Linear issue whose identifier changed since, when its Linear ID is the same.
- **No draft for a text that is already a job.** The job ID follows the issue text, so once a text is approved, no draft of it can ever become a job. `approve` looks at the jobs before it reserves requests or builds anything: a job for this text of the issue (also under a Linear identifier that changed since) refuses the draft, with or without `--again`; jobs for other texts of the issue need `--again`, as before. Drafting, editing a draft and creating the job share one check, so they cannot drift apart.
- **A build may not use a cache mount.** `RUN --mount=type=cache` keeps its files from one build for the next in the container runtime's storage, which every build shares. A candidate's build could then plant files that the build of the unchanged application picks up, so the preview the reviewer explores and the baseline run would test the candidate's files, not the base; one candidate could also reach another. Builds already run without network, so a cache only saves time. The Dockerfile check refuses a cache mount in every build and says why; bind mounts from earlier stages of the same build and tmpfs mounts stay allowed.

## Consequences

- A person still approves every suite, but reads and corrects instead of writing from nothing.
- Approving an issue now costs model requests and a base build, and takes minutes instead of seconds.
- Builder skills are visible to the builder by design; the CLI says so when one is added.
- The baseline run turns a weak draft (a check that already passes on the base while claiming to test new behaviour) into something the person sees, not something they must notice.
