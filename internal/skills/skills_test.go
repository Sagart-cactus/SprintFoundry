package skills

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

const goodMD = "---\nname: code-review\ndescription: Reviews a diff.\n---\n\n# Code review\n"

func write(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func goodDir(t *testing.T) string {
	dir := t.TempDir()
	write(t, dir, "SKILL.md", []byte(goodMD))
	write(t, dir, "notes/checklist.md", []byte("one\ntwo\n"))
	return dir
}

func TestLoadAcceptsAWellFormedSkill(t *testing.T) {
	dir := goodDir(t)
	a, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.Name != "code-review" || a.Description != "Reviews a diff." {
		t.Fatalf("got %q %q", a.Name, a.Description)
	}
	if !strings.HasPrefix(a.Digest, "sha256:") || len(a.Archive) == 0 {
		t.Fatalf("digest %q", a.Digest)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, f := range []string{"SKILL.md", "notes/checklist.md"} {
		if err := os.Chtimes(filepath.Join(dir, f), old, old); err != nil {
			t.Fatal(err)
		}
	}
	b, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.Digest != b.Digest {
		t.Fatalf("digest changed: %s vs %s", a.Digest, b.Digest)
	}
}

func TestLoadRefuses(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"no SKILL.md": func(t *testing.T, dir string) {
			write(t, dir, "README.md", []byte("hi"))
		},
		"missing name": func(t *testing.T, dir string) {
			write(t, dir, "SKILL.md", []byte("---\ndescription: x\n---\n"))
		},
		"bad name": func(t *testing.T, dir string) {
			write(t, dir, "SKILL.md", []byte("---\nname: Bad Name\ndescription: x\n---\n"))
		},
		"missing description": func(t *testing.T, dir string) {
			write(t, dir, "SKILL.md", []byte("---\nname: ok\n---\n"))
		},
		"symlink": func(t *testing.T, dir string) {
			if err := os.Symlink("SKILL.md", filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
		},
		"file over 5 MB": func(t *testing.T, dir string) {
			write(t, dir, "big.bin", binary(5*1024*1024+1))
		},
		"51 files": func(t *testing.T, dir string) {
			fillFiles(t, dir, 51)
		},
		".git directory": func(t *testing.T, dir string) {
			write(t, dir, ".git/config", []byte("[core]\n"))
		},
		".git file": func(t *testing.T, dir string) {
			write(t, dir, "sub/.git", []byte("gitdir: ../x\n"))
		},
		"empty nested .git directory": func(t *testing.T, dir string) {
			if err := os.MkdirAll(filepath.Join(dir, "a", "b", ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"invalid UTF-8 in md": func(t *testing.T, dir string) {
			write(t, dir, "bad.md", []byte{0xff, 0xfe, 'a'})
		},
		"NUL byte beside a hidden character": func(t *testing.T, dir string) {
			write(t, dir, "notes.md", []byte("a\x00b\u202ec"))
		},
		"NUL byte beside a hidden character in a txt": func(t *testing.T, dir string) {
			write(t, dir, "notes.txt", []byte("a\x00b\u200bc"))
		},
		"NUL and hidden character in valid UTF-8": func(t *testing.T, dir string) {
			write(t, dir, "blob.dat", []byte("a\x00b\u202ec"))
		},
		"txt with invalid UTF-8": func(t *testing.T, dir string) {
			write(t, dir, "notes.txt", []byte{'a', 0xff, 'b'})
		},
		"upper-case extension with invalid UTF-8": func(t *testing.T, dir string) {
			write(t, dir, "NOTES.YAML", []byte{'a', 0xff, 'b'})
		},
		"NUL byte in a md file": func(t *testing.T, dir string) {
			write(t, dir, "notes.md", []byte("a\x00b"))
		},
		"non-ASCII name": func(t *testing.T, dir string) {
			write(t, dir, "\u00e9.md", []byte("x"))
		},
		"over-long name": func(t *testing.T, dir string) {
			write(t, dir, strings.Repeat("a", 120)+".md", []byte("x"))
		},
		"upper-case .GIT": func(t *testing.T, dir string) {
			write(t, dir, ".GIT/config", []byte("x"))
		},
		"hidden character": func(t *testing.T, dir string) {
			write(t, dir, "SKILL.md", []byte(goodMD+"a‮b\n"))
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			dir := goodDir(t)
			mutate(t, dir)
			if name == "no SKILL.md" {
				_ = os.Remove(filepath.Join(dir, "SKILL.md"))
			}
			_, err := Load(dir)
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
			if strings.Contains(name, ".git") && !strings.Contains(err.Error(), ".git") {
				t.Fatalf("message %q does not name the path", err)
			}
		})
	}
}

func TestArchiveRoundTrip(t *testing.T) {
	a, err := Load(goodDir(t))
	if err != nil {
		t.Fatal(err)
	}
	b, err := FromArchive(a.Archive)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("round trip differs")
	}
	if _, err := FromArchive([]byte("not a tar")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("garbage: got %v", err)
	}
}

func TestContainsFindsASecret(t *testing.T) {
	dir := goodDir(t)
	write(t, dir, "notes/key.txt", []byte("token=s3cr3t-value\n"))
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Contains("s3cr3t-value"); err != nil || !ok {
		t.Errorf("secret not found: %v %v", ok, err)
	}
	for _, secret := range []string{"absent", ""} {
		if ok, err := s.Contains(secret); err != nil || ok {
			t.Errorf("%q: false positive: %v %v", secret, ok, err)
		}
	}
	if _, err := (Skill{}).Contains("x"); err == nil {
		t.Error("a zero-value skill must be an error, not a clean result")
	}
	if _, err := (Skill{Archive: []byte("junk")}).Contains("x"); err == nil {
		t.Error("a corrupt archive must be an error")
	}
}

func TestFileBlobsMatchGit(t *testing.T) {
	dir := goodDir(t)
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.FileBlobs()
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, f := range []string{"SKILL.md", "notes/checklist.md"} {
		out, err := exec.Command("git", "hash-object", filepath.Join(dir, f)).Output()
		if err != nil {
			t.Skipf("git unavailable: %v", err)
		}
		want = append(want, strings.TrimSpace(string(out)))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

// fillFiles makes dir hold exactly n files, SKILL.md included.
func fillFiles(t *testing.T, dir string, n int) {
	t.Helper()
	write(t, dir, "SKILL.md", []byte(goodMD))
	for i := 1; i < n; i++ {
		write(t, dir, filepath.Join("f", "file"+strconv.Itoa(i)), []byte("x"))
	}
}

func TestLoadFileCountLimit(t *testing.T) {
	dir := t.TempDir()
	fillFiles(t, dir, 50)
	if _, err := Load(dir); err != nil {
		t.Fatalf("50 files: %v", err)
	}
	write(t, dir, "f/one-more", []byte("x"))
	if _, err := Load(dir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("51 files: got %v", err)
	}
}

func TestLoadSizeLimit(t *testing.T) {
	const limit = 5 * 1024 * 1024
	dir := t.TempDir()
	write(t, dir, "SKILL.md", []byte(goodMD))
	write(t, dir, "big.bin", binary(limit-len(goodMD)))
	if _, err := Load(dir); err != nil {
		t.Fatalf("exactly 5 MiB: %v", err)
	}
	write(t, dir, "big.bin", binary(limit-len(goodMD)+1))
	if _, err := Load(dir); !errors.Is(err, ErrInvalid) {
		t.Fatalf("5 MiB + 1: got %v", err)
	}
}

type entry struct {
	name     string
	body     string
	mode     int64
	typeflag byte
	uid      int
	mtime    time.Time
	link     string
}

// rawTar builds an archive by hand, so a test can make one Load never would.
func rawTar(t *testing.T, entries []entry, trailer string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		if e.typeflag == 0 {
			e.typeflag = tar.TypeReg
		}
		if e.mode == 0 {
			e.mode = 0o644
		}
		h := &tar.Header{Name: e.name, Mode: e.mode, Typeflag: e.typeflag, Uid: e.uid,
			ModTime: e.mtime, Linkname: e.link, Format: tar.FormatUSTAR}
		if e.typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return append(buf.Bytes(), trailer...)
}

func TestFromArchiveRefuses(t *testing.T) {
	md := entry{name: "code-review/SKILL.md", body: goodMD}
	many := []entry{md}
	for i := 0; i < 50; i++ {
		many = append(many, entry{name: "code-review/f" + strconv.Itoa(i), body: "x"})
	}
	cases := map[string][]entry{
		"dot-dot name":        {md, {name: "code-review/../evil", body: "x"}},
		"absolute name":       {md, {name: "/etc/passwd", body: "x"}},
		"symlink entry":       {md, {name: "code-review/l", typeflag: tar.TypeSymlink, link: "SKILL.md"}},
		"directory entry":     {md, {name: "code-review/d/", typeflag: tar.TypeDir}},
		"second top folder":   {md, {name: "other/x", body: "x"}},
		"folder not the name": {{name: "wrong/SKILL.md", body: goodMD}},
		".git entry":          {md, {name: "code-review/.git/config", body: "x"}},
		"51 files":            many,
		"oversize entry":      {md, {name: "code-review/big.bin", body: string(binary(5 * 1024 * 1024))}},
		"duplicate path":      {md, {name: "code-review/a", body: "1"}, {name: "code-review/a", body: "2"}},
		"duplicate SKILL.md":  {md, {name: "code-review/SKILL.md", body: "---\nname: code-review\ndescription: other\n---\n"}},
		"hidden character":    {{name: "code-review/SKILL.md", body: goodMD + "\u202e"}},
		"bad mode":            {{name: "code-review/SKILL.md", body: goodMD, mode: 0o4755}},
		"non-zero owner":      {{name: "code-review/SKILL.md", body: goodMD, uid: 1000}},
		"non-zero mtime":      {{name: "code-review/SKILL.md", body: goodMD, mtime: time.Unix(1700000000, 0)}},
		"no SKILL.md":         {{name: "code-review/other.md", body: "x"}},
		"unsorted":            {{name: "code-review/b", body: "x"}, md},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := FromArchive(rawTar(t, entries, "")); !errors.Is(err, ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
		})
	}
	t.Run("bytes after the end marker", func(t *testing.T) {
		data := rawTar(t, []entry{md}, "trailing")
		if _, err := FromArchive(data); !errors.Is(err, ErrInvalid) {
			t.Fatalf("got %v, want ErrInvalid", err)
		}
	})
	t.Run("the clean archive is accepted", func(t *testing.T) {
		if _, err := FromArchive(rawTar(t, []entry{md}, "")); err != nil {
			t.Fatal(err)
		}
	})
}

func TestArchiveIsCanonical(t *testing.T) {
	dir := goodDir(t)
	if err := os.Chmod(filepath.Join(dir, "notes/checklist.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(s.Archive))
	modes := map[string]int64{}
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		modes[h.Name] = h.Mode
		if h.Uid != 0 || h.Gid != 0 || !h.ModTime.IsZero() && h.ModTime.Unix() != 0 {
			t.Errorf("%s: uid %d gid %d mtime %v", h.Name, h.Uid, h.Gid, h.ModTime)
		}
	}
	if modes["code-review/SKILL.md"] != 0o644 || modes["code-review/notes/checklist.md"] != 0o755 {
		t.Fatalf("modes %v", modes)
	}
}

// binary returns n bytes that are not valid UTF-8, so the file is binary.
func binary(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = 0xff
	}
	return b
}

func TestLoadAcceptsBinaryFiles(t *testing.T) {
	dir := goodDir(t)
	// A PNG-like header, then bytes that decode to U+200B.
	write(t, dir, "icon.png", []byte{0x89, 'P', 'N', 'G', 0x00, 0xe2, 0x80, 0x8b, 0xff})
	if _, err := Load(dir); err != nil {
		t.Fatal(err)
	}
}
