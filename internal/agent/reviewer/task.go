package reviewer

import (
	"fmt"
	"sort"
	"strings"
)

// Task is what the reviewer is given: the issue, the actors with their test
// headers, where the unchanged application runs and, when redrafting, the
// earlier draft and the person's note. It never holds code, the rest of the
// run spec or a key.
type Task struct {
	IssueText string
	// Actors maps each actor name in the run spec to its test headers.
	Actors     map[string]map[string]string
	PreviewURL string
	// PreviousDraft and Note are set when a person asks for a new draft.
	PreviousDraft *Draft
	Note          string
}

// Output paths, outside any code.
const (
	SuitePath     = "/workspace/checks.yaml"
	InterfacePath = "/workspace/interface.md"
	RationalePath = "/workspace/rationale.md"
)

// formatExample shows one check of each kind, each with its baseline. A test
// parses it as a draft.
const formatExample = `version: 1
actors: [owner, member]
checks:
  - id: export-owner
    criterion: export-csv
    baseline: fails
    http:
      as: owner
      request: GET /invoices/export.csv
      expect:
        status: 200
        header: { content-type: text/csv }
  - id: invoices-denied
    criterion: invoices-owner-only
    baseline: passes
    http:
      as: member
      request: GET /invoices
      expect:
        status: 403
  - id: export-button
    criterion: export-csv
    baseline: fails
    holdout: true
    browser:
      as: owner
      open: /invoices
      expect:
        visible: { role: button, name: Export CSV }
`

// TaskText is what the reviewer is told: the issue, the actors, the preview,
// the check format and the rules, and when redrafting the earlier draft and
// the person's note. It holds nothing from the repository.
func TaskText(t Task) string {
	var b strings.Builder
	b.WriteString("You draft the acceptance checks for the issue below, before anyone builds it.\n")
	b.WriteString("A person reviews your draft. A builder then implements the issue without seeing your checks,\n")
	b.WriteString("and only the approved checks decide whether its change is accepted.\n\n")

	b.WriteString("Rules:\n")
	b.WriteString("- There is no code here: you get no code of the application, and none is available. Do not look for it.\n")
	b.WriteString("- The application, unchanged, is running at " + t.PreviewURL + " (also in the environment as PREVIEW_URL).\n")
	b.WriteString("  Use it, for example with curl, to find its routes, pages, statuses, content types and data.\n")
	b.WriteString("  Send an actor's headers with a request to see what that actor sees. Nothing else is reachable.\n")
	b.WriteString("- Mark every check with its baseline: `baseline: fails` when it tests behaviour the issue asks for,\n")
	b.WriteString("  which the unchanged application does not have yet; `baseline: passes` when it guards behaviour that\n")
	b.WriteString("  already works and must keep working. Your checks are run against the unchanged application to confirm this.\n")
	b.WriteString("- You may mark checks `holdout: true`. The builder never learns anything about a holdout check.\n")
	b.WriteString("- Use only the actors listed below.\n")
	b.WriteString("- If part of the issue cannot be checked in this format, say so in the rationale.\n\n")

	b.WriteString("Write three files:\n")
	b.WriteString("- " + SuitePath + ": the check suite, in the format below.\n")
	b.WriteString("- " + InterfacePath + ": interface notes for the builder, in Markdown. Only the contract facts a builder\n")
	b.WriteString("  needs to pass your checks and cannot know from the issue: routes, statuses, content types, and the roles\n")
	b.WriteString("  and names of controls. Never anything about a holdout check, and never expected body or page text\n")
	b.WriteString("  that the issue does not state. Leave it empty if the issue already says everything.\n")
	b.WriteString("- " + RationalePath + ": a short rationale for the person: what you checked, what you found on the\n")
	b.WriteString("  application, and anything you could not check.\n\n")

	b.WriteString("## The issue\n\n")
	b.WriteString(strings.TrimSpace(t.IssueText))
	b.WriteString("\n\n## Actors and their headers\n\n")
	names := make([]string, 0, len(t.Actors))
	for name := range t.Actors {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(&b, "- %s\n", name)
		headers := make([]string, 0, len(t.Actors[name]))
		for h := range t.Actors[name] {
			headers = append(headers, h)
		}
		sort.Strings(headers)
		for _, h := range headers {
			fmt.Fprintf(&b, "  - %s: %s\n", h, t.Actors[name][h])
		}
	}

	b.WriteString("\n## The check format\n\n")
	b.WriteString("A suite is one YAML document. Each check has an `id` and names the `criterion` it tests (both lower-case\n")
	b.WriteString("letters, digits and hyphens; choose criterion IDs from the issue's goals), a `baseline`, an optional\n")
	b.WriteString("`holdout`, and exactly one kind, `http` or `browser`. `as` names an actor from `actors`. A request\n")
	b.WriteString("target or page is a path on the application: one leading slash, never a host. There are no scripts\n")
	b.WriteString("and no selectors.\n\n")
	b.WriteString("```yaml\n" + formatExample + "```\n\n")
	b.WriteString("Expectations; every one that is set must hold:\n")
	b.WriteString("- `http` (`request: METHOD /path`, with GET, HEAD, POST, PUT, PATCH or DELETE):\n")
	b.WriteString("  - `status`: the HTTP status.\n")
	b.WriteString("  - `header`: an exact value per header name; for `content-type` only the media type is compared.\n")
	b.WriteString("  - `body_contains`, `body_not_contains`: text in the body.\n")
	b.WriteString("  - `json`: a dotted path of object keys (no array indexes) in a JSON body equals a string,\n")
	b.WriteString("    boolean, number or null, for example `json: { invoice.status: paid }`.\n")
	b.WriteString("- `browser` (`open: /path`, in a headless browser):\n")
	b.WriteString("  - `visible`, `hidden`: an element by accessible role and name, `{ role: button, name: Export CSV }`.\n")
	b.WriteString("  - `text_visible`: text visible on the page.\n")
	b.WriteString("  - `url_matches`: a regular expression the final URL matches.\n")

	if d := t.PreviousDraft; d != nil {
		b.WriteString("\n## Your earlier draft\n\n")
		b.WriteString("A person read it and asked for a new one. Write all three files again, in full.\n\n")
		section := func(title, text string) {
			f := fence(text)
			fmt.Fprintf(&b, "%s:\n\n%s\n%s\n%s\n\n", title, f, strings.TrimRight(text, "\n"), f)
		}
		section("checks.yaml", string(d.Suite))
		section("interface.md", d.Interface)
		section("rationale.md", d.Rationale)
		if note := strings.TrimSpace(t.Note); note != "" {
			b.WriteString("## What the person asks you to change\n\n")
			b.WriteString(note)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// fence returns a run of backticks longer than any in text, so text cannot
// close its own block.
func fence(text string) string {
	longest, run := 0, 0
	for _, r := range text {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}
