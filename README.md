# SprintFoundry v1

**Status: pre-alpha, under construction on the `v1` branch.** The released product is v0.7 on the [`main` branch](https://github.com/Sagart-cactus/SprintFoundry/tree/main). What works today: the demo below; `sprintfoundry run`, which runs Codex CLI on your own repository in a sandbox that holds no key; and `sprintfoundry check`, which checks GitHub pull requests and merged commits.

SprintFoundry v1 answers one question before a change is released: *did an independent check pass on this exact image?*

1. A requester approves the acceptance criteria and a small check suite. Both are hashed and frozen before any code exists.
2. An existing coding agent (Codex CLI first) builds the change inside a sandbox that holds no credentials.
3. The controller builds the image from a run spec the builder cannot edit and records its digest.
4. A check runner with no model in it runs the frozen checks against that digest. Controller code grades the results.
5. The controller signs the evidence. At release, `sprintfoundry verify` asks for a short-lived decision bound to the image, the criteria and the purpose.

The builder never sees the checks and never grades its own work.

## Try the demo

You need Go 1.25 or newer, `make`, `git`, and Docker or Podman. Nothing else is installed and no API key is used.

```bash
make build
```

```bash
./sprintfoundry demo
```

The demo plays two recorded builders against one feature request:

1. The first implements the feature and also rewrites a test and the Dockerfile. Its checks pass, and it is still held for a person to review.
2. The second ships a defect. The check runner catches it on that exact image, the builder is told only which criterion failed and what a user would notice, and its repair passes.

It asks the release gate about all three images, writes an evidence report, and prints two `sprintfoundry verify` commands you can run yourself. A run takes under a minute once the Postgres and Python base images are pulled, and you can run it as often as you like.

```bash
./sprintfoundry down --purge
```

**What the demo does not prove.** The candidates run in ordinary containers. That keeps honest mistakes apart, and it is not a security boundary against a hostile agent. The demo's signing key is generated on your machine and can only sign for the `demo` purpose.

## Run Codex CLI on your own repository

`sprintfoundry run` takes three files you write and approve first, and a repository:

```bash
export OPENAI_API_KEY=...
```

```bash
./sprintfoundry run --repo path/to/app --criteria criteria.md --checks checks.yaml --runspec runspec.yaml
```

- **criteria.md** says what to build, in plain words. Codex CLI sees this, and nothing else.
- **checks.yaml** is the frozen check suite. Codex CLI never sees it. See `internal/demo/checks.yaml` and `docs/design/0003-check-suite.md`.
- **runspec.yaml** says how to build and preview the app, which base images are allowed and which paths need a person's review. See `internal/demo/runspec.yaml` and `docs/design/0001-run-spec.md`.

Codex CLI runs in a container whose only network peer is a proxy. The proxy holds the key and forwards only the model calls Codex needs. It refuses tools that would run on the provider's side, and any URL or stored file in a request that the provider would fetch. It allows only the `--model` you chose, caps each request at `--max-output-tokens` (default 32000), stops after `--max-requests` requests (default 60), and tells the provider not to store the conversation. Codex sees your repository's files at HEAD without its history. Your repository is copied, never changed. The first run builds an agent image with Node and Codex CLI, which needs network access.

`OPENAI_API_KEY` is read by `sprintfoundry`, written to a private file for a moment, and handed to the proxy container, whose settings hold it until the container is removed at the end of the run. `sprintfoundry down` removes a proxy left behind by an interrupted run.

The sandbox's isolation depends on internal container networks. Podman is fine. Docker Engine before 26.0 lets internal networks reach outside DNS servers, so `run` refuses it.

## Check GitHub pull requests

Register a repository's inputs once. They live with SprintFoundry, never in the repository:

```bash
./sprintfoundry register --repo owner/app --criteria criteria.md --checks checks.yaml --runspec runspec.yaml
```

Check a pull request. SprintFoundry builds its head, runs the checks on that exact image and posts an advisory `sprintfoundry/checks` status:

```bash
./sprintfoundry check --repo owner/app --pr 12
```

After merging, check the merged commit. Its image is the release candidate, and `sprintfoundry verify` accepts only that image:

```bash
./sprintfoundry check --repo owner/app --commit <merge commit>
```

Both use your `gh` login. The token stays with SprintFoundry and never reaches a sandbox. See `docs/design/0008-github-with-the-operators-login.md`.

## Build from GitHub issues

Label an issue `sprintfoundry`. Nothing happens until you approve it. The first call drafts the checks and shows you everything on one screen, and a second call with `--digest` approves exactly what you saw:

```bash
./sprintfoundry approve --repo owner/app --issue 42
```

```bash
./sprintfoundry approve --repo owner/app --issue 42 --digest sha256:...
```

You can still write the check suite yourself and pass it with `--checks checks.yaml`. A suite without `baseline` fields is approved as it always was: the first call shows the criteria and the skills, and the second call with `--digest` approves exactly that.

Run the controller. It builds each approved issue with Codex CLI in a sandbox and checks every candidate on its exact image. Stop or kill it at any point; on the next start each job carries on from where it was:

```bash
./sprintfoundry serve --workers 2
```

A passing change waits for you: pushing it runs the repository's own CI on it. Look at the commit, then let the controller push the branch and open the pull request (or start `serve --auto-publish` to skip this):

```bash
./sprintfoundry jobs
```

```bash
./sprintfoundry publish --job job-42-1a2b3c4d
```

A job that stopped because of errors, for example during an outage, can be queued again with `./sprintfoundry retry --job ID`. See `docs/design/0009-durable-controller.md`.

The builder writes the pull request's title and body. SprintFoundry cleans them, so they notify nobody and close or link no other issue (`@name` becomes `＠name`, `#12` becomes `＃12`), and adds a footer: the job's own issue, the evidence, and "Built by SprintFoundry with Codex CLI".

Upgrading from milestone 3: stop every running `serve` before starting the new one against the same database.

## Build from Linear issues

The issue can also come from Linear; the change still goes to a GitHub repository. Give SprintFoundry a Linear API key (read access is enough; it stays with the controller) and name the repository:

```bash
export LINEAR_API_KEY=lin_api_...
```

```bash
./sprintfoundry approve --repo owner/app --linear ENG-123
```

The rest works as for GitHub issues. `serve` also lists open Linear issues labelled `sprintfoundry`. The branch carries the identifier and the pull request says `Fixes ENG-123`, so Linear's GitHub integration links them and moves the issue when the pull request merges. SprintFoundry never writes to Linear. See `docs/design/0010-linear-issues-and-builder-written-pull-requests.md`.

## Roles, skills and drafted checks

SprintFoundry has two agent roles. Both run Codex CLI in a sandbox with no key.

| | Builder | Reviewer |
|---|---|---|
| Job | Writes the change | Drafts the checks and the interface notes |
| Is given | The repository, the criteria, feedback | The issue text and the unchanged application, running as a preview |
| Never gets | The checks, the run spec, any key | Any code, any key |
| Model | `serve --builder-model` (default: `--model`) | `approve --reviewer-model` |

The reviewer only drafts. It never judges a candidate. Only the frozen suite, run by the check runner, can pass a change.

**Drafting.** `approve` without `--checks` builds the unchanged application at the head of the target branch, lets the reviewer look at it, and runs the reviewer's draft against it. Each drafted check says whether it should fail on the unchanged application (`baseline: fails`, new behaviour) or pass (`baseline: passes`, existing behaviour). A check that does neither is flagged, not dropped. The screen shows the issue text, the interface notes the builder will get, every check with what it did, the reviewer's rationale, the skills each role will get, and a digest. Then:

- `approve ... --digest D` approves the stored draft, built on the commit it was drafted against and under the run spec it was drafted with. The reviewer is not asked again.
- `approve ... --digest D --redraft "note"` asks the reviewer for another draft with your note. `--redraft` needs `--digest`.
- The draft is also written as files under `<home>/drafts/<prefix>/`. Edit them and pass `--checks` and `--interface` to run the edited draft against the unchanged application again. If you delete the `baseline` fields, it is approved like a hand-written suite.

The evaluation allowance and the request cap are counted per issue text, so editing the notes gives the builder nothing new. Drafting and building share the cap, and a draft is refused before any model call once the cap is used.

**Skills.** A skill is a folder with a `SKILL.md` that has `name` and `description`. You register skills with SprintFoundry, never through the repository, and each one belongs to a role:

```bash
./sprintfoundry skills add --role builder --from ./skills/company-conventions
```

```bash
./sprintfoundry skills add --role reviewer --repo owner/app --from ./skills/api-testing
```

```bash
./sprintfoundry skills add --role builder --from https://github.com/org/skills --path go-style --commit 0123abc...
```

```bash
./sprintfoundry skills list
```

```bash
./sprintfoundry skills remove --role builder --name company-conventions
```

Without `--repo`, a skill is for every repository. A source on GitHub is fetched once, at the commit you name, and stored. The builder reads everything in a builder skill, so never put checks in one. A skill that holds a key or token is refused, and so is one with a `.git` inside. Each job freezes the skills of each role when you approve it. They are copied into the sandbox's home, to both `~/.agents/skills` and `~/.codex/skills`, and never into the repository. A passing change that copies a skill file into the code goes to a person, and the evidence names the builder's skill list. See `docs/design/0011-roles-skills-and-drafted-checks.md`.

## Layout

| Path | What it holds |
|---|---|
| `cmd/sprintfoundry` | The single binary |
| `cmd/sprintfoundry-runner` | The check runner that goes into a container; it has no model |
| `cmd/sprintfoundry-proxy` | The sandbox's only way out: holds the model key and filters requests |
| `internal/` | Controller, evaluation, release gate, store, signer and the demo |
| `docs/design/` | Design decisions, each with the rejected option |
| `docs/spec/` | Behaviour spec that the tests implement |

## Build

```bash
make build
```

```bash
make test
```

Tests that need Postgres read `SPRINTFOUNDRY_TEST_DATABASE_URL`. Tests that need containers use Docker or Podman if one is running.

## Licence

Apache-2.0. See [LICENSE](LICENSE).
