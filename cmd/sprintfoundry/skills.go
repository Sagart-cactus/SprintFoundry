package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/sagart-cactus/sprintfoundry/internal/forge/github"
	"github.com/sagart-cactus/sprintfoundry/internal/forge/linear"
	"github.com/sagart-cactus/sprintfoundry/internal/skills"
	"github.com/sagart-cactus/sprintfoundry/internal/store/postgres"
)

const skillsUsage = `Usage:
  sprintfoundry skills add --role builder|reviewer [--repo OWNER/NAME] --from DIR
  sprintfoundry skills add --role builder|reviewer [--repo OWNER/NAME] --from URL --path P --commit SHA
  sprintfoundry skills list
  sprintfoundry skills remove --role builder|reviewer [--repo OWNER/NAME] --name NAME

A skill is a folder with a SKILL.md. Without --repo it applies to every repository.
`

const builderSkillWarning = "Builder skills are read by the builder. Do not put checks, expected values or secrets in them."

var commitID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// openSkillStore opens the controller's store. Tests replace it.
var openSkillStore = func(ctx context.Context, home string) (*postgres.Store, error) {
	env, err := open(ctx, home, func(string, ...any) {})
	if err != nil {
		return nil, err
	}
	return env.store, nil
}

func skillsCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, skillsUsage)
		return 2
	}
	switch args[0] {
	case "add":
		return skillsAdd(args[1:], stdout, stderr)
	case "list":
		return skillsList(args[1:], stdout, stderr)
	case "remove":
		return skillsRemove(args[1:], stdout, stderr)
	case "help", "--help", "-h":
		fmt.Fprint(stdout, skillsUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "sprintfoundry skills: unknown subcommand %q\n\n%s", args[0], skillsUsage)
		return 2
	}
}

func validSkillRole(role string) bool {
	return role == postgres.RoleBuilder || role == postgres.RoleReviewer
}

// skillScope turns --repo into the registry's repository: empty means every
// repository. ok is false when the flag is set but is not OWNER/NAME.
func skillScope(repo string) (string, bool) {
	if repo == "" {
		return "", true
	}
	if !github.ValidRepo(repo) {
		return "", false
	}
	return githubRepository(repo), true
}

func skillsAdd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("skills add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := homeFlag(fs)
	role := fs.String("role", "", "the role that reads the skill: builder or reviewer (required)")
	repo := fs.String("repo", "", "apply to this GitHub repository, as owner/name (default: every repository)")
	from := fs.String("from", "", "a skill folder, or with --commit a https://github.com/OWNER/REPO URL or a local Git repository (required)")
	subpath := fs.String("path", "", "with --commit: the skill folder inside the repository")
	commit := fs.String("commit", "", "fetch exactly this commit (40 lowercase hex characters)")
	fs.Usage = func() {
		fmt.Fprint(stderr, "Usage: sprintfoundry skills add --role builder|reviewer [--repo OWNER/NAME] (--from DIR | --from URL --path P --commit SHA)\n\n"+
			"Registers a skill for a role. A skill of the same name is replaced. A Git source is read at exactly\n"+
			"the commit given, so later changes to the repository change nothing.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	repository, scopeOK := skillScope(*repo)
	gitSource := *commit != "" || *subpath != ""
	if !validSkillRole(*role) || !scopeOK || *from == "" || fs.NArg() != 0 ||
		(gitSource && (!commitID.MatchString(*commit) || !validSkillPath(*subpath))) {
		fs.Usage()
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	fail := func(err error) int { fmt.Fprintf(stderr, "sprintfoundry: %v\n", err); return 1 }

	var sk skills.Skill
	var err error
	if gitSource {
		sk, err = loadSkillFromGit(ctx, *from, *subpath, *commit)
	} else {
		sk, err = skills.Load(*from)
	}
	if err != nil {
		return fail(err)
	}
	if err := refuseSecrets(ctx, sk, stderr); err != nil {
		return fail(err)
	}
	if *role == postgres.RoleBuilder {
		fmt.Fprintln(stdout, builderSkillWarning)
	}
	store, err := openSkillStore(ctx, *home)
	if err != nil {
		return fail(err)
	}
	defer store.Close()
	if err := store.PutSkill(ctx, *role, repository, sk); err != nil {
		return fail(err)
	}
	fmt.Fprintf(stdout, "Registered %s skill %s (%s) for %s.\n", *role, printable(sk.Name), shortDigest(sk.Digest), scopeText(repository))
	return 0
}

func skillsList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("skills list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := homeFlag(fs)
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		fmt.Fprint(stderr, "Usage: sprintfoundry skills list\n")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	store, err := openSkillStore(ctx, *home)
	if err != nil {
		fmt.Fprintf(stderr, "sprintfoundry: %v\n", err)
		return 1
	}
	defer store.Close()
	rows, err := store.RegisteredSkills(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "sprintfoundry: %v\n", err)
		return 1
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "No skills are registered.")
		return 0
	}
	for _, r := range rows {
		fmt.Fprintf(stdout, "%-9s %-28s %-28s %s\n", printable(r.Role), printable(scopeText(r.Repository)), printable(r.Name), printable(shortDigest(r.Digest)))
	}
	return 0
}

func skillsRemove(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("skills remove", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := homeFlag(fs)
	role := fs.String("role", "", "the role the skill is registered for (required)")
	repo := fs.String("repo", "", "the repository it is registered for, as owner/name (default: every repository)")
	name := fs.String("name", "", "the skill's name (required)")
	fs.Usage = func() {
		fmt.Fprint(stderr, "Usage: sprintfoundry skills remove --role builder|reviewer [--repo OWNER/NAME] --name NAME\n\n"+
			"Unregisters a skill. Jobs that already froze it keep it.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	repository, scopeOK := skillScope(*repo)
	if !validSkillRole(*role) || !scopeOK || *name == "" || fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	fail := func(err error) int { fmt.Fprintf(stderr, "sprintfoundry: %v\n", err); return 1 }
	store, err := openSkillStore(ctx, *home)
	if err != nil {
		return fail(err)
	}
	defer store.Close()
	if err := store.RemoveSkill(ctx, *role, repository, *name); err != nil {
		if errors.Is(err, postgres.ErrNotFound) {
			return fail(fmt.Errorf("no %s skill %s is registered for %s", *role, printable(*name), scopeText(repository)))
		}
		return fail(err)
	}
	fmt.Fprintf(stdout, "Removed %s skill %s for %s.\n", *role, printable(*name), scopeText(repository))
	return 0
}

func scopeText(repository string) string {
	if repository == "" {
		return "all repositories"
	}
	return strings.TrimPrefix(repository, "github.com/")
}

// shortDigest is the first twelve hex characters of a sha256:<hex> digest.
func shortDigest(d string) string {
	d = strings.TrimPrefix(d, "sha256:")
	if len(d) > 12 {
		d = d[:12]
	}
	return d
}

// skillSecret is a secret no skill may hold: a skill is handed to an agent,
// and shown to people who read it. Kind names the secret in messages; its
// value is never shown.
type skillSecret struct{ kind, value string }

// The kinds of secret a skill is checked against.
const (
	secretModelKey = "the model key (OPENAI_API_KEY)"
	secretGHToken  = "the GitHub token of gh"
	secretLinear   = "the Linear key (" + linear.KeyEnv + ")"
)

// modelKeySecret, ghTokenSecret and linearKeySecret are the secrets as they
// are used. White space around a value is no part of the secret, so the
// trimmed value is searched for: it is found inside the untrimmed one too.
func modelKeySecret(key string) skillSecret  { return skillSecret{secretModelKey, key} }
func ghTokenSecret(token string) skillSecret { return skillSecret{secretGHToken, token} }
func linearKeySecret() skillSecret           { return skillSecret{secretLinear, os.Getenv(linear.KeyEnv)} }

// skillHoldingSecret returns the first skill that holds one of the secrets,
// and the kind of that secret. A secret that is not set is skipped. An
// archive that cannot be read is an error, never a clean skill.
func skillHoldingSecret(list []skills.Skill, secrets ...skillSecret) (name, kind string, err error) {
	for _, sk := range list {
		for _, s := range secrets {
			has, err := sk.Contains(strings.TrimSpace(s.value))
			if err != nil {
				return "", "", fmt.Errorf("check skill %s for secrets: %w", printable(sk.Name), err)
			}
			if has {
				return sk.Name, s.kind, nil
			}
		}
	}
	return "", "", nil
}

// refuseSecrets refuses a skill that holds a secret the operator has here.
// A secret this process cannot see is not checked now, so it says so on
// warn; serve and approve check every skill again against the secrets they
// use before it reaches a sandbox. The error names the kind of secret,
// never its value.
func refuseSecrets(ctx context.Context, sk skills.Skill, warn io.Writer) error {
	secrets := []skillSecret{modelKeySecret(os.Getenv("OPENAI_API_KEY")), linearKeySecret()}
	ghCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if token, err := github.TokenFromGH(ghCtx); err == nil {
		secrets = append(secrets, ghTokenSecret(token))
	} else {
		secrets = append(secrets, ghTokenSecret(""))
	}
	var unchecked []string
	for _, s := range secrets {
		if strings.TrimSpace(s.value) == "" {
			unchecked = append(unchecked, s.kind)
		}
	}
	if len(unchecked) > 0 {
		fmt.Fprintf(warn, "Warning: skill %s was not checked for these secrets, which this shell does not have: %s. "+
			"It is checked again against the secrets in use before it reaches an agent.\n", printable(sk.Name), strings.Join(unchecked, ", "))
	}
	_, kind, err := skillHoldingSecret([]skills.Skill{sk}, secrets...)
	if err != nil {
		return err
	}
	if kind != "" {
		return fmt.Errorf("skill %s holds a secret (%s) and was not registered; remove it from the skill", printable(sk.Name), kind)
	}
	return nil
}

// validSkillPath accepts a relative, clean, slash separated path inside a
// repository.
func validSkillPath(p string) bool {
	return p != "" && p != "." && !strings.ContainsAny(p, "\\\x00") && filepath.IsLocal(filepath.FromSlash(p)) && path.Clean(p) == p
}

// loadSkillFromGit reads the skill folder at path in exactly one commit of a
// GitHub repository or of a local Git repository. Everything it creates is
// removed again.
func loadSkillFromGit(ctx context.Context, source, subpath, commit string) (skills.Skill, error) {
	tmp, err := os.MkdirTemp("", "sprintfoundry-skill-*")
	if err != nil {
		return skills.Skill{}, err
	}
	defer os.RemoveAll(tmp)
	store := filepath.Join(tmp, "store.git")

	if strings.Contains(source, "://") {
		repo, ok := githubRepoFromURL(source)
		if !ok {
			return skills.Skill{}, fmt.Errorf("%s is not a https://github.com/OWNER/REPO URL; only GitHub repositories and local Git repositories are read", printable(source))
		}
		token, err := github.TokenFromGH(ctx)
		if err != nil {
			return skills.Skill{}, err
		}
		if err := github.Fetch(ctx, store, repo, commit, token); err != nil {
			return skills.Skill{}, err
		}
	} else if err := fetchLocalCommit(ctx, store, source, commit); err != nil {
		return skills.Skill{}, err
	}

	out := filepath.Join(tmp, "out")
	if err := os.Mkdir(out, 0o700); err != nil {
		return skills.Skill{}, err
	}
	var archive bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", "--git-dir", store, "-c", "core.hooksPath="+os.DevNull, "archive", "--format=tar", commit, "--", subpath)
	cmd.Env = gitEnv()
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &archive, &stderr
	if err := cmd.Run(); err != nil {
		return skills.Skill{}, fmt.Errorf("git archive %s %s: %v: %s", commit[:12], printable(subpath), err, printable(strings.TrimSpace(stderr.String())))
	}
	if err := extractTar(&archive, out); err != nil {
		return skills.Skill{}, err
	}
	return skills.Load(filepath.Join(out, filepath.FromSlash(subpath)))
}

// githubRepoFromURL accepts https://github.com/OWNER/REPO, with an optional
// .git, and nothing else.
func githubRepoFromURL(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	repo := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git")
	return repo, github.ValidRepo(repo)
}

// fetchLocalCommit copies one commit of a local Git repository into a new
// bare repository.
func fetchLocalCommit(ctx context.Context, store, source, commit string) error {
	abs, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return fmt.Errorf("%s is not a Git repository", printable(source))
	}
	for _, args := range [][]string{
		{"init", "--bare", "--quiet", store},
		{"--git-dir", store, "-c", "protocol.file.allow=always", "-c", "uploadpack.allowAnySHA1InWant=true",
			"fetch", "--quiet", "--no-tags", "--depth=1", "file://" + abs, commit},
	} {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull}, args...)...)
		cmd.Env = gitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %v: %s", args[0], err, printable(strings.TrimSpace(string(out))))
		}
	}
	return nil
}

// gitEnv ignores the operator's and the system's Git configuration.
func gitEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1"}
}

// extractTar writes the regular files and folders of a tar into dir and
// refuses everything else, including paths that leave dir.
func extractTar(r io.Reader, dir string) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read the archive: %w", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !filepath.IsLocal(filepath.FromSlash(name)) {
			return fmt.Errorf("the archive holds the path %s, which leaves its folder", printable(h.Name))
		}
		dest := filepath.Join(dir, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dest, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return err
			}
			mode := os.FileMode(0o600)
			if h.Mode&0o111 != 0 {
				mode = 0o700
			}
			f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("the archive holds %s, which is not a regular file or folder; a skill may hold only those", printable(h.Name))
		}
	}
}
