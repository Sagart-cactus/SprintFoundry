// Package dockerfile checks a builder-written Dockerfile before the
// controller builds it.
//
// A build runs with no network for its RUN steps, but that is not the whole
// story: a FROM line makes the runtime contact a registry, a syntax directive
// makes it download and run a different build front end, and ADD can fetch a
// URL, all outside the build's own network setting. The check therefore
// allows only base images the run spec lists, and refuses the instructions
// that reach outside the build context.
package dockerfile

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sagart-cactus/sprintfoundry/internal/textsafe"
)

// ErrRefused is returned for a Dockerfile the controller will not build.
var ErrRefused = errors.New("dockerfile: refused")

// instructions are the Dockerfile instructions the check knows. Any other
// keyword is refused.
var instructions = map[string]bool{
	"FROM": true, "RUN": true, "CMD": true, "LABEL": true, "EXPOSE": true, "ENV": true, "ADD": true, "COPY": true,
	"ENTRYPOINT": true, "VOLUME": true, "USER": true, "WORKDIR": true, "ARG": true, "ONBUILD": true,
	"STOPSIGNAL": true, "HEALTHCHECK": true, "SHELL": true, "MAINTAINER": true,
}

// printable keeps a refused word on one line of the message.
func printable(s string) string { return strconv.QuoteToASCII(s) }

var (
	directive = regexp.MustCompile(`^#\s*([A-Za-z]+)\s*=`)
	stageName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)
)

// Check refuses a Dockerfile that uses a base image outside allowedBases or
// an instruction that reaches outside the build context. Base images are
// compared as exact strings, so the run spec should list them by digest.
func Check(content []byte, allowedBases []string) error {
	refuse := func(line int, format string, args ...any) error {
		return fmt.Errorf("%w: line %d: %s", ErrRefused, line, fmt.Sprintf(format, args...))
	}
	allowed := map[string]bool{"scratch": true}
	for _, base := range allowedBases {
		allowed[base] = true
	}

	lines := strings.Split(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n")
	// The builder and this check must split the file into the same lines
	// and words. They agree on spaces, tabs and line feeds; any other
	// control character or white space (a lone carriage return, a vertical
	// tab, a no-break space) may be read differently, for example after a
	// backslash that would then end an instruction for one and continue it
	// for the other. Such a file is refused as a whole, as is a character a
	// terminal would not show.
	for n, l := range lines {
		if !utf8.ValidString(l) {
			return refuse(n+1, "the line is not valid UTF-8")
		}
		for _, r := range l {
			if r != '\t' && (unicode.IsControl(r) || (unicode.IsSpace(r) && r != ' ') || textsafe.Hidden(r)) {
				return refuse(n+1, "character U+%04X is not allowed: only spaces and tabs may separate words", r)
			}
		}
	}
	// stages maps each stage name to its index.
	stages := map[string]int{}
	stageCount := 0
	sawInstruction := false

	for i := 0; i < len(lines); i++ {
		start := i + 1
		line := trimBlanks(lines[i])
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			// Parser directives are only honoured before the first
			// instruction. None of them is needed, and two of them change how
			// the rest of the file is read or which program reads it.
			if m := directive.FindStringSubmatch(line); m != nil && !sawInstruction {
				return refuse(start, "parser directive %q is not allowed", strings.ToLower(m[1]))
			}
			continue
		}
		// Join continuation lines exactly as the builder does. A line
		// continues when it ends in a backslash followed by nothing but
		// spaces and tabs. The backslash and those are removed and the next
		// line with text is appended as it is: no space is added and its
		// leading blanks are kept, so a word split at the break stays one
		// word. Empty lines and comment lines inside a continued instruction
		// are skipped.
		line = strings.TrimLeft(lines[i], " \t")
		for {
			body, continued := cutContinuation(line)
			if !continued {
				break
			}
			line = body
			for i+1 < len(lines) {
				i++
				if next := trimBlanks(lines[i]); next == "" || strings.HasPrefix(next, "#") {
					continue
				}
				line += lines[i]
				break
			}
			if line == body {
				break // the file ended inside the continuation
			}
		}
		fields := strings.FieldsFunc(line, isBlank)
		if len(fields) == 0 {
			continue // a lone backslash at the end of the file
		}
		sawInstruction = true
		keyword := strings.ToUpper(fields[0])
		args := fields[1:]
		if keyword == "ONBUILD" && len(args) > 0 {
			keyword, args = strings.ToUpper(args[0]), args[1:]
		}
		// A line the check cannot place is refused, never skipped: the
		// builder may read it as part of an instruction.
		if !instructions[keyword] || keyword == "ONBUILD" {
			return refuse(start, "%s is not a Dockerfile instruction this check knows", printable(fields[0]))
		}
		flags, rest := splitFlags(args)
		// The builder removes quotes and backslashes from a flag and expands
		// build arguments in it before it reads it, so --mount="type=cache"
		// or --mount=$X can be a cache mount. This check does neither: it
		// refuses any flag that needs them, rather than read it differently.
		for _, f := range flags {
			if strings.ContainsAny(f, "\"'\\$") {
				return refuse(start, "%s flag %s holds a quote, a backslash or a variable, which this check does not read the way the builder does", keyword, printable(f))
			}
		}
		// The builder splits flag words byte by byte, so a byte of a UTF-8
		// letter such as 0xA0 in "à" or 0x85 in "ą" separates two flags
		// for it and none for this check. Only plain ASCII is allowed in an
		// instruction, except in a LABEL, which may hold any text but no
		// flag.
		if keyword == "LABEL" {
			if strings.Contains(line, "--") {
				return refuse(start, "LABEL holds \"--\", which the builder may read as a flag")
			}
		} else if b := firstNonASCII(line); b >= 0 {
			return refuse(start, "%s holds byte 0x%02X; only ASCII is allowed outside a LABEL, because the builder splits flags byte by byte", keyword, b)
		}
		// The JSON form of ADD, COPY and VOLUME is decoded by the builder,
		// escapes included. It is decoded here too, and the checks below
		// run on what it decodes to; an escape is refused outright.
		if (keyword == "ADD" || keyword == "COPY" || keyword == "VOLUME") && len(rest) > 0 && strings.HasPrefix(rest[0], "[") {
			text := strings.Join(rest, " ")
			if strings.Contains(text, "\\") {
				return refuse(start, "%s in JSON form holds a backslash, which the builder decodes as an escape", keyword)
			}
			var list []string
			if err := json.Unmarshal([]byte(text), &list); err != nil {
				return refuse(start, "%s in JSON form is not a list of strings: %v", keyword, err)
			}
			rest = list
		}
		// A here-document's lines are not instructions, and this check
		// cannot tell where one ends. The builder opens one on any word like
		// <<NAME or 3<<NAME, so any "<<" in an instruction is refused. That
		// also refuses a here-string (<<<) and a left shift, which a build
		// can write another way.
		if strings.Contains(line, "<<") {
			return refuse(start, "%s holds \"<<\", which the builder may read as the start of a here-document; here-documents are not allowed. Write a here-string (<<<) or a left shift (<<) another way, for example with echo and a pipe", keyword)
		}

		switch keyword {
		case "FROM":
			if len(rest) == 0 {
				return refuse(start, "FROM names no image")
			}
			image := rest[0]
			if strings.Contains(image, "$") {
				return refuse(start, "FROM %q uses a variable, so the base image cannot be checked", image)
			}
			// The builder looks a stage up by its exact name and takes any
			// other name for an image, so the check does the same.
			if _, earlier := stages[image]; !allowed[image] && !earlier {
				return refuse(start, "base image %q is not in the run spec's list", image)
			}
			if len(rest) >= 3 && strings.EqualFold(rest[1], "AS") {
				name := rest[2]
				if !stageName.MatchString(name) {
					return refuse(start, "stage name %q is not valid: it must be lower case letters, digits, '_', '.' and '-', as written in every reference to it", name)
				}
				stages[name] = stageCount
			}
			stageCount++
		case "COPY", "ADD":
			for _, f := range flags {
				if from, ok := strings.CutPrefix(f, "--from="); ok && !isEarlierStage(from, stages, stageCount) {
					return refuse(start, "%s --from=%s takes files from outside this build", keyword, from)
				}
			}
			if keyword == "ADD" {
				for _, src := range rest {
					// The builder expands variables in a source and removes
					// quotes and backslashes from it.
					if strings.Contains(src, "$") {
						return refuse(start, "ADD source %s uses a variable, so it cannot be checked", printable(src))
					}
					lower := strings.ToLower(strings.NewReplacer(`"`, "", "'", "", `\`, "").Replace(src))
					if strings.Contains(lower, "://") || strings.HasPrefix(lower, "git@") || strings.HasPrefix(lower, "[git@") {
						return refuse(start, "ADD fetches %q from the network", src)
					}
				}
			}
		case "RUN":
			for _, f := range flags {
				switch {
				case strings.HasPrefix(f, "--network="):
					if v := strings.TrimPrefix(f, "--network="); v != "none" && v != "default" {
						return refuse(start, "RUN --network=%s is not allowed", v)
					}
				case strings.HasPrefix(f, "--security="):
					return refuse(start, "RUN %s is not allowed", f)
				case strings.HasPrefix(f, "--mount="):
					if err := checkMount(strings.TrimPrefix(f, "--mount="), stages, stageCount); err != nil {
						return refuse(start, "RUN --mount: %v", err)
					}
				default:
					// A flag the check does not know is refused, not passed
					// to a builder that might read it.
					return refuse(start, "RUN flag %s is not allowed", printable(f))
				}
			}
		}
	}
	if stageCount == 0 {
		return fmt.Errorf("%w: the file has no FROM instruction", ErrRefused)
	}
	return nil
}

// isBlank reports whether r separates words: a space or a tab, the only
// white space the check lets through.
func isBlank(r rune) bool { return r == ' ' || r == '\t' }

// trimBlanks removes spaces and tabs around a line.
func trimBlanks(s string) string { return strings.Trim(s, " \t") }

// cutContinuation removes a trailing backslash and the spaces and tabs
// after it, and reports whether there was one.
func cutContinuation(line string) (string, bool) {
	trimmed := strings.TrimRight(line, " \t")
	if !strings.HasSuffix(trimmed, "\\") {
		return line, false
	}
	return strings.TrimSuffix(trimmed, "\\"), true
}

// splitFlags separates the leading --flags of an instruction from the rest.
func splitFlags(args []string) (flags, rest []string) {
	for i, a := range args {
		if !strings.HasPrefix(a, "--") {
			return args[:i], args[i:]
		}
	}
	return args, nil
}

// isEarlierStage reports whether ref names a stage before the current one,
// whose index is stageCount-1: by its exact name, or by its index written
// as a plain decimal number. Anything else, the current stage included, the
// builder may take for an image to pull.
func isEarlierStage(ref string, stages map[string]int, stageCount int) bool {
	if i, ok := stages[ref]; ok {
		return i < stageCount-1
	}
	n, err := strconv.Atoi(ref)
	return err == nil && strconv.Itoa(n) == ref && n >= 0 && n < stageCount-1
}

// firstNonASCII returns the first byte of s that is not ASCII, or -1.
func firstNonASCII(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return int(s[i])
		}
	}
	return -1
}

func checkMount(spec string, stages map[string]int, stageCount int) error {
	// A mount this check cannot read is refused, never taken for a bind
	// mount: no quotes or backslashes, and exactly one type key.
	if strings.ContainsAny(spec, "\"'\\") {
		return fmt.Errorf("mount %q holds a quote or a backslash, which this check does not read the way the builder does", spec)
	}
	// The builder resolves every from= of a mount, pulling an image for
	// each one it cannot place, and keeps the last: no key may repeat.
	values := map[string]string{}
	count := map[string]int{}
	for _, part := range strings.Split(spec, ",") {
		key, value, _ := strings.Cut(part, "=")
		key = strings.ToLower(key)
		values[key] = value
		count[key]++
	}
	if count["type"] != 1 {
		return fmt.Errorf("mount %q must name its type once, as type=bind or type=tmpfs", spec)
	}
	for key, n := range count {
		if n > 1 {
			return fmt.Errorf("mount %q names %q more than once", spec, key)
		}
	}
	kind := strings.ToLower(values["type"])
	from, hasFrom := values["from"]
	// A cache mount keeps its files between builds, so one build's files
	// would reach another: a candidate's into the unchanged application the
	// reviewer explores and baselines run against, or into another
	// candidate. Builds have no network, so a cache only saves time.
	if kind == "cache" {
		return fmt.Errorf("mount type %q keeps files from one build for the next, so a candidate could change another build; it is not allowed", kind)
	}
	if kind != "bind" && kind != "tmpfs" {
		return fmt.Errorf("mount type %q is not allowed", kind)
	}
	if hasFrom && !isEarlierStage(from, stages, stageCount) {
		return fmt.Errorf("mount from %q takes files from outside this build", from)
	}
	return nil
}
