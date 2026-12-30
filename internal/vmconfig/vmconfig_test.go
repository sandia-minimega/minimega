// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package vmconfig

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// writeConfigs writes files, by their path below it, to a new folder.
func writeConfigs(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

func TestReadConfig(t *testing.T) {
	other := writeConfigs(t, map[string]string{
		"p.conf": "packages = \"p\"\noverlay = \"o\"",
	})

	tests := []struct {
		name        string
		files       map[string]string
		constraints []string
		want        Config // {dir} in an overlay is the folder of head.conf
	}{
		{
			name: "packages and comments",
			files: map[string]string{"head.conf": `
// comment
packages = "linux-headers openvswitch-switch" // more comments
/* a comment
of two lines */
packages = "bash"`},
			want: Config{Packages: []string{"linux-headers", "openvswitch-switch", "bash"}},
		},
		{
			name: "raw string and quoted string",
			files: map[string]string{
				"head.conf": "packages = `a\n\tb`\npostbuild = `\ntest \"testing\"\ntest2`\npostbuild = \"echo  hi\"",
			},
			want: Config{
				Packages:   []string{"a", "b"},
				Postbuilds: []string{"\ntest \"testing\"\ntest2", "echo  hi"},
			},
		},
		{
			name:  "unknown escape in a string",
			files: map[string]string{"head.conf": `postbuild = "grep \d"`},
			want:  Config{Postbuilds: []string{`grep \d`}},
		},
		{
			// Bug: the quotes at the ends of a raw string were lost.
			name: "quotes at the ends of a string",
			files: map[string]string{
				"head.conf": "postbuild = `echo \"a b\"`\npostbuild = \"`date`\"\npostbuild = `\"/a b\" c`\npostbuild = ``",
			},
			want: Config{Postbuilds: []string{`echo "a b"`, "`date`", `"/a b" c`, ""}},
		},
		{
			name:  "line comment with no line break",
			files: map[string]string{"head.conf": "packages = \"a\" // /* b"},
			want:  Config{Packages: []string{"a"}},
		},
		{
			name:  "overlays",
			files: map[string]string{"head.conf": `overlay = "/abs/x/ rel rel2/"`},
			want:  Config{Overlays: []string{"/abs/x", "{dir}/rel", "{dir}/rel2"}},
		},
		{
			name:  "empty values",
			files: map[string]string{"head.conf": "parents = \"\"\noverlay = \"\""},
		},
		{
			name: "parent chain",
			files: map[string]string{
				"head.conf": "parents = \"a.conf b.conf\"\npackages = \"head1 head2\"\noverlay = \"/head\"\npostbuild = \"echo head\"",
				"a.conf":    "parents = \"c.conf\"\npackages = \"a1 a2\"\noverlay = \"/a\"\npostbuild = \"echo a\"",
				"b.conf":    "packages = \"b1\"\noverlay = \"/b\"\npostbuild = \"echo b\"",
				"c.conf":    "packages = \"c1\"\noverlay = \"/c\"\npostbuild = \"echo c\"",
			},
			want: Config{
				Parents:    []string{"c.conf", "a.conf", "b.conf"},
				Packages:   []string{"c1", "a1", "a2", "b1", "head1", "head2"},
				Overlays:   []string{"/c", "/a", "/b", "/head"},
				Postbuilds: []string{"echo c", "echo a", "echo b", "echo head"},
			},
		},
		{
			name: "parent in a folder",
			files: map[string]string{
				"head.conf":  `parents = "sub/p.conf"`,
				"sub/p.conf": "parents = \"q.conf\"\noverlay = \"o\"",
				"sub/q.conf": `packages = "q"`,
			},
			want: Config{
				Parents:  []string{"q.conf", "sub/p.conf"},
				Packages: []string{"q"},
				Overlays: []string{"{dir}/sub/o"},
			},
		},
		{
			name: "parent with the name of the head config",
			files: map[string]string{
				"head.conf":     `parents = "sub/head.conf"`,
				"sub/head.conf": `packages = "a"`,
			},
			want: Config{
				Parents:  []string{"sub/head.conf"},
				Packages: []string{"a"},
			},
		},
		{
			name:  "parent with an absolute path",
			files: map[string]string{"head.conf": `parents = "` + other + `/p.conf"`},
			want: Config{
				Parents:  []string{other + "/p.conf"},
				Packages: []string{"p"},
				Overlays: []string{other + "/o"},
			},
		},
		{
			name: "shared parent",
			files: map[string]string{
				"head.conf": `parents = "a.conf b.conf"`,
				"a.conf":    `parents = "c.conf"`,
				"b.conf":    `parents = "c.conf"`,
				"c.conf":    "",
			},
			want: Config{Parents: []string{"c.conf", "a.conf", "c.conf", "b.conf"}},
		},
		{
			name:        "constraint that matches",
			files:       map[string]string{"head.conf": "// +build debian amd64\npackages = \"a\""},
			constraints: []string{"debian", "amd64"},
			want:        Config{Packages: []string{"a"}},
		},
		{
			name:        "constraint that does not match",
			files:       map[string]string{"head.conf": "// +build debian amd64\npackages = \"a\"\npackages = \"b\""},
			constraints: []string{"debian"},
			want:        Config{Packages: []string{"b"}},
		},
		{
			name:        "parent under a constraint that does not match",
			files:       map[string]string{"head.conf": "// +build x86\nparents = \"none.conf\""},
			constraints: []string{"debian"},
		},
		{
			name:        "last constraint wins",
			files:       map[string]string{"head.conf": "// +build ubuntu\n// +build debian\npackages = \"a\""},
			constraints: []string{"debian"},
			want:        Config{Packages: []string{"a"}},
		},
		{
			name:        "negated constraint that is set",
			files:       map[string]string{"head.conf": "// +build !debian\npackages = \"a\""},
			constraints: []string{"debian", "!debian"},
		},
		{
			name:        "negated constraint that is not set",
			files:       map[string]string{"head.conf": "// +build !ubuntu\npackages = \"a\""},
			constraints: []string{"debian", "amd64"},
			want:        Config{Packages: []string{"a"}},
		},
		{
			name:  "negated constraint with no constraints set",
			files: map[string]string{"head.conf": "// +build !ubuntu\npackages = \"a\""},
			want:  Config{Packages: []string{"a"}},
		},
		{
			name: "negated constraint with a different one",
			files: map[string]string{"head.conf": `
// +build !ubuntu amd64
packages = "a"
// +build amd64 !ubuntu
packages = "b"
// +build !ubuntu arm64
packages = "c"
// +build !debian amd64
packages = "d"
// +build amd64 !debian
packages = "e"
// +build !ubuntu !arm64
packages = "f"`},
			constraints: []string{"debian", "amd64"},
			want:        Config{Packages: []string{"a", "b", "f"}},
		},
		{
			name: "words that are not one constraint",
			files: map[string]string{"head.conf": `
// +build !
packages = "a"
// +build !!debian
packages = "b"
// +build !ubuntu,amd64
packages = "c"
// +build debian,amd64
packages = "d"`},
			constraints: []string{"debian", "amd64"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeConfigs(t, tt.files)

			want := tt.want
			want.Path = filepath.Join(dir, "head.conf")
			want.Constraints = tt.constraints
			for i, o := range want.Overlays {
				want.Overlays[i] = strings.Replace(o, "{dir}", dir, 1)
			}

			got, err := ReadConfig(want.Path, tt.constraints...)
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("config mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// An overlay that does not exist can be next to the config that names it, and
// not next to a different one.
func TestReadConfigOverlayFolder(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  string // {dir} is the folder of the files
	}{
		{"path from the repository", map[string]string{
			"head.conf":   `parents = "misc/b.conf"`,
			"misc/b.conf": `overlay = "misc/ov/"`,
			"misc/ov/f":   "",
		}, "{dir}/misc/ov"},
		{"absolute path of a different machine", map[string]string{
			"head.conf": `overlay = "/none/ov"`,
			"ov/f":      "",
		}, "{dir}/ov"},
		{"both", map[string]string{
			"head.conf": `overlay = "a/ov"`,
			"a/ov/f":    "",
			"ov/f":      "",
		}, "{dir}/a/ov"},
		{"folder of the head config", map[string]string{
			"head.conf": `parents = "b/b.conf"`,
			"b/b.conf":  `overlay = "none/ov"`,
			"ov/f":      "",
		}, "{dir}/b/none/ov"},
		{"folder of another parent", map[string]string{
			"head.conf": `parents = "a/a.conf b/b.conf"`,
			"a/a.conf":  "",
			"a/ov/f":    "",
			"b/b.conf":  `overlay = "none/ov"`,
		}, "{dir}/b/none/ov"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeConfigs(t, tt.files)

			c, err := ReadConfig(filepath.Join(dir, "head.conf"))
			if err != nil {
				t.Fatal(err)
			}
			want := strings.Replace(tt.want, "{dir}", dir, 1)
			if diff := cmp.Diff([]string{want}, c.Overlays); diff != "" {
				t.Errorf("overlays (-want +got):\n%s", diff)
			}
		})
	}
}

// A relative parent is first looked for in the current folder.
func TestReadConfigParentInCurrentFolder(t *testing.T) {
	head := filepath.Join(writeConfigs(t, map[string]string{
		"head.conf": `parents = "p.conf"`,
	}), "head.conf")
	t.Chdir(writeConfigs(t, map[string]string{
		"p.conf": `packages = "p"`,
	}))

	got, err := ReadConfig(head)
	if err != nil {
		t.Fatal(err)
	}
	want := Config{Path: head, Parents: []string{"p.conf"}, Packages: []string{"p"}}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("config mismatch (-want +got):\n%s", diff)
	}
}

func TestReadConfigErrors(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  string // {dir} is the folder of head.conf
	}{
		{
			name:  "key is a string",
			files: map[string]string{"head.conf": `"a" = "b"`},
			want:  "expected identifier",
		},
		{
			name:  "no equals sign",
			files: map[string]string{"head.conf": `packages "x"`},
			want:  "expected '='",
		},
		{
			name:  "value is a number",
			files: map[string]string{"head.conf": `packages = 35`},
			want:  "expected string",
		},
		{
			name:  "unknown key",
			files: map[string]string{"head.conf": `boo = "x"`},
			want:  "invalid key boo",
		},
		{
			name:  "missing parent",
			files: map[string]string{"head.conf": `parents = "none.conf"`},
			want:  "{dir}/none.conf",
		},
		{
			name: "bad parent of a parent",
			files: map[string]string{
				"head.conf": `parents = "a.conf"`,
				"a.conf":    `parents = "b.conf"`,
				"b.conf":    `boo = "x"`,
			},
			want: "invalid key boo",
		},
		{
			name:  "string with no end",
			files: map[string]string{"head.conf": "packages = \"a\"\npackages = \"b\npackages = \"c\""},
			want:  "{dir}/head.conf:2:12 malformed config: literal not terminated",
		},
		{
			name:  "string with no end in the last line",
			files: map[string]string{"head.conf": `packages = "a`},
			want:  "{dir}/head.conf:1:12 malformed config: literal not terminated",
		},
		{
			name:  "raw string with no end",
			files: map[string]string{"head.conf": "packages = \"a\"\npostbuild = `\necho\npackages = \"b\"\n"},
			want:  "{dir}/head.conf:2:13 malformed config: literal not terminated",
		},
		{
			name:  "comment with no end",
			files: map[string]string{"head.conf": "packages = \"a\"\n\n/* b\npackages = \"c\"\n"},
			want:  "{dir}/head.conf:3:1 malformed config: comment not terminated",
		},
		{
			name:  "string with no end under a constraint that does not match",
			files: map[string]string{"head.conf": "// +build x86\npackages = \"a\n"},
			want:  "{dir}/head.conf:2:12 malformed config: literal not terminated",
		},
		{
			name: "raw string with no end in a parent",
			files: map[string]string{
				"head.conf": `parents = "a.conf"`,
				"a.conf":    "postbuild = `echo",
			},
			want: "{dir}/a.conf:1:13 malformed config: literal not terminated",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := writeConfigs(t, tt.files)
			want := strings.Replace(tt.want, "{dir}", dir, 1)

			_, err := ReadConfig(filepath.Join(dir, "head.conf"))
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("got error %v, want one that contains %q", err, want)
			}
		})
	}
}

// A typo'd top-level config path must be an error, not an empty config.
func TestReadConfigMissingFile(t *testing.T) {
	if _, err := ReadConfig(filepath.Join(t.TempDir(), "typo.conf")); err == nil {
		t.Fatal("expected error for missing config file, got nil")
	}
}

// A top-level config that cannot be opened for a non-ENOENT reason must error.
func TestReadConfigUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	p := filepath.Join(t.TempDir(), "a.conf")
	if err := os.WriteFile(p, []byte(""), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(p); err == nil {
		t.Fatal("expected error for unreadable config file, got nil")
	}
}

// Bug: a config that opens but cannot be read, such as a folder, gave an empty
// config and no error.
func TestReadConfigReadError(t *testing.T) {
	dir := writeConfigs(t, map[string]string{
		"head.conf":     `parents = "folder"`,
		"folder/a.conf": `packages = "a"`,
	})
	folder := filepath.Join(dir, "folder")

	tests := []struct {
		name string
		path string
	}{
		{"head config", folder},
		{"parent", filepath.Join(dir, "head.conf")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ReadConfig(tt.path)
			if err == nil || !strings.Contains(err.Error(), folder) {
				t.Errorf("got error %v, want one that contains %q", err, folder)
			}
		})
	}
}

// failingReader returns its errors in turn.
type failingReader []error

func (r *failingReader) Read([]byte) (int, error) {
	err := (*r)[0]
	*r = (*r)[1:]

	return 0, err
}

func TestErrReaderKeepsFirstError(t *testing.T) {
	first := errors.New("first")
	r := &errReader{r: &failingReader{first, errors.New("second")}}

	for range 2 {
		if _, err := r.Read(nil); err == nil {
			t.Error("Read gave no error")
		}
	}

	if r.err != first {
		t.Errorf("got error %v, want %v", r.err, first)
	}
}

// A read error in a string or a comment is the error, not the missing end.
func TestParseReadErrorBeforeEnd(t *testing.T) {
	tests := []struct {
		name string
		in   string
	}{
		{"string", `packages = "a`},
		{"raw string", "packages = `a"},
		{"start of a string", `packages = "`},
		{"comment", "/* a"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := errors.New("read failed")
			f := io.MultiReader(strings.NewReader(tt.in), iotest.ErrReader(want))

			if err := parse(f, "head.conf", nil, &Config{}); !errors.Is(err, want) {
				t.Errorf("got error %v, want %v", err, want)
			}
		})
	}
}

// A bad config with no end, such as a device, gives an error at its first bad
// token.
func TestReadConfigNoEnd(t *testing.T) {
	path := filepath.Join(t.TempDir(), "head.conf")
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}

	// a reader of the pipe gets no EOF while this file is open
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if _, err := f.WriteString("\"a\" = \"b\"\n"); err != nil {
		t.Fatal(err)
	}

	polltest.Within(t, "ReadConfig", func() {
		_, err := ReadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "expected identifier") {
			t.Errorf("got error %v, want one that contains %q", err, "expected identifier")
		}
	})
}

// Bug: a loop of parents was read until the process ended.
func TestReadConfigParentLoop(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
	}{
		{"itself", map[string]string{
			"head.conf": `parents = "head.conf"`,
		}},
		{"two files", map[string]string{
			"head.conf": `parents = "b.conf"`,
			"b.conf":    `parents = "head.conf"`,
		}},
		{"parent of the head config", map[string]string{
			"head.conf": `parents = "a.conf"`,
			"a.conf":    `parents = "a.conf"`,
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ReadConfig(filepath.Join(writeConfigs(t, tt.files), "head.conf"))
			if err == nil || !strings.Contains(err.Error(), "is its own parent") {
				t.Errorf("got error %v, want one that contains %q", err, "is its own parent")
			}
		})
	}
}

// The parents of a config are relative to the folder that it is read from, so a
// file that is read again through a link is not always a loop.
func TestReadConfigLinkedParent(t *testing.T) {
	dir := writeConfigs(t, map[string]string{
		"next.conf":     `parents = "sub/head.conf"`,
		"sub/head.conf": `parents = "next.conf"`,
		"sub/next.conf": `packages = "a"`,
	})
	head := filepath.Join(dir, "head.conf")
	if err := os.Symlink(filepath.Join("sub", "head.conf"), head); err != nil {
		t.Fatal(err)
	}

	got, err := ReadConfig(head)
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Path:     head,
		Parents:  []string{"next.conf", "sub/head.conf", "next.conf"},
		Packages: []string{"a"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("config mismatch (-want +got):\n%s", diff)
	}
}

// TestShippedConfigs reads each config of the repository.
func TestShippedConfigs(t *testing.T) {
	paths, err := filepath.Glob("../../misc/vmbetter_configs/*.conf")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("no configs in misc/vmbetter_configs")
	}
	paths = append(paths, "../../tests/live/image/live.conf", "example.conf")

	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			c, err := ReadConfig(path, "debian", "amd64")
			if err != nil {
				t.Fatal(err)
			}
			if len(c.Packages) == 0 {
				t.Error("config has no packages")
			}

			if path != "example.conf" {
				return
			}
			if len(c.Packages) != 8 {
				t.Errorf("got %v packages, want 8: %q", len(c.Packages), c.Packages)
			}
			if diff := cmp.Diff([]string{"/home/fritz/overlay"}, c.Overlays); diff != "" {
				t.Errorf("overlays mismatch (-want +got):\n%s", diff)
			}
			if len(c.Postbuilds) != 1 {
				t.Errorf("got %v postbuilds, want 1: %q", len(c.Postbuilds), c.Postbuilds)
			}
		})
	}
}

func FuzzReadConfig(f *testing.F) {
	example, err := os.ReadFile("example.conf")
	if err != nil {
		f.Fatal(err)
	}

	// the target skips an input with the word parents
	f.Add(strings.ReplaceAll(string(example), "parents", "base"))
	f.Add("// +build debian\npackages = \"a b\"\noverlay = `/x/ y//` // c\npostbuild = \"echo\"")
	f.Add("/* c */ overlay = \"/\"")

	f.Fuzz(func(t *testing.T, in string) {
		// a parent can be any file of the host
		if strings.Contains(in, "parents") {
			return
		}

		path := filepath.Join(t.TempDir(), "head.conf")
		if err := os.WriteFile(path, []byte(in), 0o644); err != nil {
			t.Fatal(err)
		}

		c, err := ReadConfig(path, "debian", "amd64")
		if err != nil {
			return
		}

		for _, p := range c.Packages {
			if len(strings.Fields(p)) != 1 || strings.TrimSpace(p) != p {
				t.Errorf("package %q is empty or has white space", p)
			}
		}
		for _, o := range c.Overlays {
			// a relative overlay with enough ".." is the root folder
			if !filepath.IsAbs(o) || (o != "/" && strings.HasSuffix(o, "/")) {
				t.Errorf("overlay %q is not absolute or ends with a slash", o)
			}
		}
		if len(c.Parents) != 0 {
			t.Errorf("got parents %q, want none", c.Parents)
		}
	})
}

// A command in a raw string stays as it is.
func TestReadConfigRawString(t *testing.T) {
	path := filepath.Join(t.TempDir(), "head.conf")
	rapid.Check(t, func(t *rapid.T) {
		// the scanner refuses a NUL, and a BOM at the start of the file only
		want := strings.NewReplacer("`", "'", "\x00", " ").Replace(rapid.String().Draw(t, "command"))
		if err := os.WriteFile(path, []byte("postbuild = `"+want+"`"), 0o644); err != nil {
			t.Fatal(err)
		}

		c, err := ReadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff([]string{want}, c.Postbuilds); diff != "" {
			t.Errorf("postbuild (-want +got):\n%s", diff)
		}
	})
}
