package skills

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
			write(t, dir, "big.bin", make([]byte, 5*1024*1024+1))
		},
		"51 files": func(t *testing.T, dir string) {
			for i := 0; i < 50; i++ {
				write(t, dir, filepath.Join("f", string(rune('a'+i/26))+string(rune('a'+i%26))), []byte("x"))
			}
		},
		"invalid UTF-8 in md": func(t *testing.T, dir string) {
			write(t, dir, "bad.md", []byte{0xff, 0xfe, 'a'})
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
	if !s.Contains("s3cr3t-value") {
		t.Error("secret not found")
	}
	if s.Contains("absent") || s.Contains("") {
		t.Error("false positive")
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
