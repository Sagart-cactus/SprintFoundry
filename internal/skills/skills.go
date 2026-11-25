// Package skills loads, checks and archives agent skill folders. A skill is
// a folder with a SKILL.md file; the archive is a deterministic tar, so the
// same folder always has the same digest.
package skills

import (
	"archive/tar"
	"bytes"
	"crypto/sha1" //nolint:gosec // Git blob IDs are SHA-1 by definition.
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/sagart-cactus/sprintfoundry/internal/textsafe"
)

const (
	maxBytes = 5 * 1024 * 1024
	maxFiles = 50
	manifest = "SKILL.md"
)

// ErrInvalid is wrapped by every error that says a skill breaks a rule.
var ErrInvalid = errors.New("skills: invalid skill")

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Skill is a checked skill folder in archive form.
type Skill struct {
	Name        string
	Description string
	// Archive is the deterministic tar of the folder.
	Archive []byte
	// Digest is sha256:<hex> of Archive.
	Digest string
}

type file struct {
	path string // slash separated, relative to the skill folder
	data []byte
	exec bool
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Load reads a skill folder and applies every rule.
func Load(dir string) (Skill, error) {
	var files []file
	var total int64
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.Name() == ".git" {
			return invalid("%s is a git entry, which a skill must not carry", rel)
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return invalid("%s is not a regular file", rel)
		}
		if len(files) >= maxFiles {
			return invalid("more than %d files", maxFiles)
		}
		total += info.Size()
		if total > maxBytes {
			return invalid("more than %d bytes", maxBytes)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files = append(files, file{path: rel, data: data, exec: info.Mode()&0o111 != 0})
		return nil
	})
	if err != nil {
		return Skill{}, err
	}
	return build(files)
}

// FromArchive checks an archive read back from the store.
func FromArchive(data []byte) (Skill, error) {
	tr := tar.NewReader(bytes.NewReader(data))
	var files []file
	var total int64
	prefix := ""
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Skill{}, invalid("unreadable archive: %v", err)
		}
		if h.Typeflag != tar.TypeReg {
			return Skill{}, invalid("archive entry %q is not a regular file", h.Name)
		}
		top, rel, ok := strings.Cut(h.Name, "/")
		if !ok || top == "" || rel == "" || path.Clean(rel) != rel || strings.HasPrefix(rel, "../") || rel == ".." {
			return Skill{}, invalid("archive entry %q is outside the skill folder", h.Name)
		}
		if prefix == "" {
			prefix = top
		} else if top != prefix {
			return Skill{}, invalid("archive entry %q is outside %s/", h.Name, prefix)
		}
		if len(files) >= maxFiles {
			return Skill{}, invalid("more than %d files", maxFiles)
		}
		total += h.Size
		if total > maxBytes {
			return Skill{}, invalid("more than %d bytes", maxBytes)
		}
		body, err := io.ReadAll(io.LimitReader(tr, h.Size+1))
		if err != nil {
			return Skill{}, invalid("unreadable archive: %v", err)
		}
		files = append(files, file{path: rel, data: body, exec: h.Mode&0o111 != 0})
	}
	s, err := build(files)
	if err != nil {
		return Skill{}, err
	}
	if prefix != s.Name {
		return Skill{}, invalid("archive folder %q does not match skill name %q", prefix, s.Name)
	}
	// Keep the bytes the store holds, so the digest stays the stored one.
	s.Archive = append([]byte(nil), data...)
	s.Digest = digest(s.Archive)
	return s, nil
}

// Contains reports whether any file holds the secret.
func (s Skill) Contains(secret string) bool {
	if secret == "" {
		return false
	}
	files, err := readArchive(s.Archive)
	if err != nil {
		return false
	}
	needle := []byte(secret)
	for _, f := range files {
		if bytes.Contains(f.data, needle) {
			return true
		}
	}
	return false
}

// FileBlobs returns the Git blob ID of every file, in path order.
func (s Skill) FileBlobs() ([]string, error) {
	files, err := readArchive(s.Archive)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(files))
	for _, f := range files {
		h := sha1.New() //nolint:gosec // Git blob IDs are SHA-1 by definition.
		fmt.Fprintf(h, "blob %d\x00", len(f.data))
		h.Write(f.data)
		ids = append(ids, hex.EncodeToString(h.Sum(nil)))
	}
	return ids, nil
}

func readArchive(data []byte) ([]file, error) {
	tr := tar.NewReader(bytes.NewReader(data))
	var files []file
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, invalid("unreadable archive: %v", err)
		}
		_, rel, _ := strings.Cut(h.Name, "/")
		body, err := io.ReadAll(tr)
		if err != nil {
			return nil, invalid("unreadable archive: %v", err)
		}
		files = append(files, file{path: rel, data: body, exec: h.Mode&0o111 != 0})
	}
}

func build(files []file) (Skill, error) {
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	var skillMD []byte
	for _, f := range files {
		for _, part := range strings.Split(f.path, "/") {
			if part == ".git" {
				return Skill{}, invalid("%s is inside a git entry, which a skill must not carry", f.path)
			}
		}
		if utf8.Valid(f.data) && !bytes.Contains(f.data, []byte{0}) {
			for _, r := range string(f.data) {
				if textsafe.Hidden(r) {
					return Skill{}, invalid("%s holds the hidden character U+%04X", f.path, r)
				}
			}
		} else if f.path == manifest {
			return Skill{}, invalid("%s is not valid text", manifest)
		} else if strings.HasSuffix(f.path, ".md") && !bytes.Contains(f.data, []byte{0}) {
			return Skill{}, invalid("%s is not valid UTF-8", f.path)
		}
		if f.path == manifest {
			skillMD = f.data
		}
	}
	if skillMD == nil {
		return Skill{}, invalid("no %s", manifest)
	}
	name, description, err := frontMatter(skillMD)
	if err != nil {
		return Skill{}, err
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		mode := int64(0o644)
		if f.exec {
			mode = 0o755
		}
		h := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name + "/" + f.path,
			Mode:     mode,
			Size:     int64(len(f.data)),
			Format:   tar.FormatUSTAR,
		}
		if err := tw.WriteHeader(h); err != nil {
			return Skill{}, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return Skill{}, err
		}
	}
	if err := tw.Close(); err != nil {
		return Skill{}, err
	}
	archive := buf.Bytes()
	return Skill{Name: name, Description: description, Archive: archive, Digest: digest(archive)}, nil
}

func frontMatter(md []byte) (name, description string, err error) {
	lines := strings.Split(strings.ReplaceAll(string(md), "\r\n", "\n"), "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], " \t") != "---" {
		return "", "", invalid("%s has no front matter", manifest)
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t") == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return "", "", invalid("%s front matter is not closed", manifest)
	}
	var fm struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(strings.Join(lines[1:end], "\n")), &fm); err != nil {
		return "", "", invalid("%s front matter: %v", manifest, err)
	}
	if !namePattern.MatchString(fm.Name) {
		return "", "", invalid("skill name %q does not match %s", fm.Name, namePattern)
	}
	if strings.TrimSpace(fm.Description) == "" {
		return "", "", invalid("skill %q has no description", fm.Name)
	}
	return fm.Name, fm.Description, nil
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}
