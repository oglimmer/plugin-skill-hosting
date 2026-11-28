package server

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFindSkillPathClash(t *testing.T) {
	cases := []struct {
		name     string
		existing []string
		path     string
		other    string // "" = no clash
		reason   string
	}{
		{"new file below an existing file", []string{"ref"}, "ref/x.md", "ref", skillPathFileFolderReason},
		{"new file where a folder exists", []string{"ref/x.md"}, "ref", "ref/x.md", skillPathFileFolderReason},
		{"deeper", []string{"a/b"}, "a/b/c/d.md", "a/b", skillPathFileFolderReason},
		{"case only", []string{"Notes.md"}, "notes.md", "Notes.md", "the paths differ only in letter case"},
		{"folder case", []string{"Scripts/a.py"}, "scripts/b.py", "Scripts/a.py", `the folders "scripts" and "Scripts" differ only in letter case`},
		{"case and file/folder", []string{"Ref"}, "ref/x.md", "Ref", skillPathFileFolderReason},
		{"same path replaces", []string{"ref/x.md"}, "ref/x.md", "", ""},
		{"siblings", []string{"ref/x.md", "ref-a"}, "ref/y.md", "", ""},
		{"prefix of a name is no folder", []string{"ref"}, "refs/x.md", "", ""},
		{"same folder, other case files differ", []string{"scripts/a.py"}, "scripts/B.py", "", ""},
		{"empty skill", nil, "a.md", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := findSkillPathClash(c.existing, c.path)
			if c.other == "" {
				if got != nil {
					t.Fatalf("unexpected clash: %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("want a clash with %q", c.other)
			}
			if got.Path != c.path || got.Other != c.other || got.Reason != c.reason {
				t.Errorf("clash = %+v, want path %q other %q reason %q", got, c.path, c.other, c.reason)
			}
		})
	}
}

func TestSkillPathClashMessages(t *testing.T) {
	c := findSkillPathClash([]string{"ref"}, "ref/x.md")
	want := `path "ref/x.md" conflicts with the existing file "ref": a path cannot be both a file and a folder`
	if got := c.errorWithExisting(); got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}

func TestFindSkillPathSetClash(t *testing.T) {
	if c := findSkillPathSetClash([]string{"b.md", "scripts/a.py", "scripts/b.py"}); c != nil {
		t.Errorf("unexpected clash: %+v", c)
	}
	// Order of the input does not change the reported pair.
	for _, in := range [][]string{{"ref/x.md", "ref"}, {"ref", "ref/x.md"}} {
		c := findSkillPathSetClash(in)
		if c == nil || c.Path != "ref/x.md" || c.Other != "ref" {
			t.Errorf("set %v: clash = %+v, want ref/x.md vs ref", in, c)
		}
	}
	if c := findSkillPathSetClash([]string{"a.md", "a.md"}); c == nil {
		t.Error("a duplicate path must clash")
	}
	if c := findSkillPathSetClash([]string{"A.md", "a.md"}); c == nil {
		t.Error("a case-only pair must clash")
	}
}

func TestSkillFileRenderSkips(t *testing.T) {
	got := skillFileConflictsOf([]string{"a", "a/b", "a/b/c", "ref-a", "ref", "ref/x.md", "z.md"})
	want := []string{"a", "a/b", "ref"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("conflicts = %v, want %v", got, want)
	}
	if got := skillFileConflictsOf([]string{"Ref", "ref/x.md", "scripts/a"}); got != nil {
		t.Errorf("case differences do not break the render, got %v", got)
	}
}

// A stored file/folder clash skips the shorter path with a WARN and renders
// every other file; an undecodable or invalid stored file skips just itself.
func TestWriteSkillFilesToWorkTree_SkipsContentProblems(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	dir := t.TempDir()
	files := []SkillFile{
		{Path: "other.md", Content: "keep"},
		{Path: "ref", Content: "file"},
		{Path: "ref/x.md", Content: "below"},
		{Path: "bad.bin", IsBinary: true, Content: "%%%not base64"},
		{Path: "../escape.md", Content: "x"},
		{Path: "skill.md", Content: "x"},
	}
	if err := writeSkillFilesToWorkTree("plug", "sk", dir, files); err != nil {
		t.Fatalf("render must not fail: %v", err)
	}
	for _, p := range []string{"other.md", "ref/x.md"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err != nil {
			t.Errorf("%s missing: %v", p, err)
		}
	}
	if info, err := os.Stat(filepath.Join(dir, "ref")); err != nil || !info.IsDir() {
		t.Errorf("ref should be the folder, err=%v", err)
	}
	for _, p := range []string{"bad.bin", "skill.md"} {
		if _, err := os.Stat(filepath.Join(dir, p)); !os.IsNotExist(err) {
			t.Errorf("%s should be skipped, err=%v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape.md")); !os.IsNotExist(err) {
		t.Errorf("a path outside the skill must never be written, err=%v", err)
	}
	out := buf.String()
	if !strings.Contains(out, `WARN: plugin "plug" skill "sk": file "ref" not published: it conflicts with "ref/x.md"`) {
		t.Errorf("WARN for the clash missing; log:\n%s", out)
	}
	if !strings.Contains(out, `file "bad.bin" not published`) {
		t.Errorf("WARN for the undecodable file missing; log:\n%s", out)
	}
}

// Errors of the work tree itself still fail the render.
func TestWriteSkillFilesToWorkTree_WorkTreeErrorsFail(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	err := writeSkillFilesToWorkTree("plug", "sk", dir, []SkillFile{{Path: "a.md", Content: "x"}})
	if err == nil {
		t.Fatal("a permission error of the work tree must fail the render")
	}
}
