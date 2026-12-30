// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unicode"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// quoteArg wrote escapes such as \u00a0, which minicli does not compile.
func TestQuoteArgCompiles(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := rapid.String().Draw(t, "s")

		c, err := minicli.Compile("echo " + quoteArg(s))
		if err != nil {
			t.Fatalf("%q does not compile: %v", quoteArg(s), err)
		}
		if diff := cmp.Diff([]string{s}, c.ListArgs["args"]); diff != "" {
			t.Fatalf("arguments (-want +got):\n%s", diff)
		}
	})
}

// TestQuoteArgEscapes checks the exact text. TestQuoteArgCompiles also passes
// for a literal carriage return, newline, or tab.
func TestQuoteArgEscapes(t *testing.T) {
	for in, want := range map[string]string{
		"a\r\n\tb":  `"a\r\n\tb"`,
		`a"b\c`:     `"a\"b\\c"`,
		"a\u00a0b":  "\"a\u00a0b\"",
		"":          `""`,
		"a\u200bb'": "\"a\u200bb'\"",
		"plain":     "plain",
	} {
		if got := quoteArg(in); got != want {
			t.Errorf("quoteArg(%q) = %s, want %s", in, got, want)
		}
	}
}

// The broadcast of an alias with a no-break space ended the daemon.
func TestVLANsAddQuotesAlias(t *testing.T) {
	setupClearVLANsBlacklist(t)
	cliTMesh(t)
	ns := cliTNamespace(t, "misc-vlan-quote")

	for i, tc := range []struct{ arg, alias string }{
		{"\"a\u00a0b\"", "a\u00a0b"},
		{"a\u200bb", "a\u200bb"},
		{`"q\"u\\o"`, `q"u\o`},
		{`"t\tb"`, "t\tb"},
		{`"a b"`, "a b"},
	} {
		want := 101 + i
		runCmdOK(t, ns, fmt.Sprintf("vlans add %s %d", tc.arg, want))

		if got, err := vlans.GetVLAN(ns.Name, tc.alias); err != nil || got != want {
			t.Errorf("VLAN of %q = %v, %v; want %v", tc.alias, got, err, want)
		}
	}
}

// The commands for a bridge with a no-break space in its name ended the daemon.
// The hosts are not in the mesh, so no command changes a bridge.
func TestNamespaceBridgeQuotesName(t *testing.T) {
	cliTFresh(t)
	ns := cliTNamespace(t, "misc-bridge-quote")

	const name = "a\u00a0b"

	ns.Hosts = map[string]bool{"192.0.2.1": true, "192.0.2.2": true}
	runCmdOK(t, ns, "ns bridge "+quoteArg(name))
	if _, ok := ns.Bridges[name]; !ok {
		t.Errorf("bridges = %v, want %q", ns.Bridges, name)
	}

	runCmdOK(t, ns, "ns del-bridge "+quoteArg(name))
	if len(ns.Bridges) != 0 {
		t.Errorf("bridges = %v after del-bridge, want none", ns.Bridges)
	}

	// "clear namespace" needs a namespace that NewNamespace made
	made := GetOrCreateNamespace("misc-bridge-clear")
	made.Hosts = map[string]bool{"192.0.2.1": true}
	made.Bridges[name] = 1
	runCmdOK(t, ns, "clear namespace "+made.Name)
	if len(made.Bridges) != 0 {
		t.Errorf("bridges = %v after clear namespace, want none", made.Bridges)
	}
}

// An alias with a space, which "vlans add" accepts, ended the daemon at the
// next recovery.
func TestRecoverVLANsAliasWithSpaces(t *testing.T) {
	setupClearVLANsBlacklist(t)
	cliTMesh(t)
	ns := cliTNamespace(t, "misc-vlan-recover")

	aliases := []string{"a\u00a0b", "a b", "a  b  c", "b\u00a0", "a\u200bb", "7 8", "plain"}
	for i, alias := range aliases {
		runCmdOK(t, ns, fmt.Sprintf("vlans add %s %d", quoteArg(alias), 101+i))
	}

	vlans.Default = vlans.NewVLANs()
	if err := recoverVLANs(); err != nil {
		t.Fatal(err)
	}

	for i, alias := range aliases {
		if got, err := vlans.GetVLAN(ns.Name, alias); err != nil || got != 101+i {
			t.Errorf("VLAN of %q = %v, %v; want %v", alias, got, err, 101+i)
		}
	}
	if got := vlans.Tabular(""); len(got) != len(aliases) {
		t.Errorf("recovered aliases = %q, want %d", got, len(aliases))
	}
}

// recoverVLANs left the vlans file open on each call.
func TestRecoverVLANsClosesFile(t *testing.T) {
	setupClearVLANsBlacklist(t)
	path := cliTWrite(t, *f_base, "vlans", "Alias VLAN\n")

	for range 5 {
		if err := recoverVLANs(); err != nil {
			t.Fatal(err)
		}
	}

	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}

	open := 0
	for _, fd := range fds {
		if dst, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); err == nil && dst == path {
			open++
		}
	}
	if open != 0 {
		t.Errorf("%d descriptors of %v are open, want 0", open, path)
	}
}

// TestMeshLinks checks the count of links and that no endpoint has a link to
// itself or two links to the same endpoint.
func TestMeshLinks(t *testing.T) {
	for n := range 65 {
		var vals []string
		for i := range n {
			vals = append(vals, strconv.Itoa(i))
		}

		// the smallest count of links with 2^links >= n
		log2 := 0
		for 1<<log2 < n {
			log2++
		}

		for pairwise, want := range map[bool]int{false: log2, true: max(n-1, 0)} {
			res := mesh(vals, pairwise)

			for _, v := range vals {
				if len(res[v]) != want {
					t.Errorf("size %d, pairwise %v: %v has %d links, want %d", n, pairwise, v, len(res[v]), want)
				}

				seen := map[string]bool{v: true}
				for _, l := range res[v] {
					if seen[l] {
						t.Errorf("size %d, pairwise %v: %v links to itself or two times to %v: %v", n, pairwise, v, l, res[v])
					}
					seen[l] = true
				}
			}

			if len(res) > n {
				t.Errorf("size %d, pairwise %v: %d endpoints", n, pairwise, len(res))
			}
		}
	}
}

// TestQuotingRoundTrip checks that the split of a joined list gives the list.
func TestQuotingRoundTrip(t *testing.T) {
	t.Run("unescapeString", func(t *testing.T) {
		words := rapid.StringMatching(`[^\s\v"\x{85}\p{Z}]+( [^\s\v"\x{85}\p{Z}]+)*`)
		rapid.Check(t, func(t *rapid.T) {
			s := rapid.SliceOfN(words, 1, 6).Draw(t, "s")
			got, err := fieldsQuoteEscape(unescapeString(s))
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(s, got); diff != "" {
				t.Fatalf("fields (-want +got):\n%s", diff)
			}
		})
	})

	// Bug: "minimega -e" lost an empty argument, and the text after a #.
	t.Run("quoteJoin", func(t *testing.T) {
		// minimega reads a quote or a backslash in a word with no space
		words := rapid.OneOf(rapid.String(), rapid.StringMatching(`[a"'\\# \t\n]*`)).Filter(func(s string) bool {
			return s != "#" && (strings.ContainsFunc(s, unicode.IsSpace) || !strings.ContainsAny(s, `"'\`))
		})
		rapid.Check(t, func(t *rapid.T) {
			s := append([]string{"x"}, rapid.SliceOfN(words, 1, 6).Draw(t, "s")...)
			c, err := minicli.Compile("echo " + quoteJoin(s))
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(s, c.ListArgs["args"]); diff != "" {
				t.Fatalf("arguments (-want +got):\n%s", diff)
			}
		})
	})

	// The shell splits the variable of "minimega -e $line" at the spaces.
	t.Run("quoteJoin of a split line", func(t *testing.T) {
		for _, line := range []string{
			`vm config append "a b"`,
			`shell echo 'x y'`,
			`vm config append "a #b c" x="1" i\\j \"k`,
			"vm launch kvm a # first",
			"# vm launch kvm a",
			"#vm launch kvm a",
			`#it's "a" \ comment`,
			`echo it's`,
		} {
			if got := quoteJoin(strings.Fields(line)); got != line {
				t.Errorf("got %s, want %s", got, line)
			}
		}
	})
}

// Bug: a quote with no end, and a word with text after its last quote, lost the
// rest of the line.
func TestFieldsQuoteEscape(t *testing.T) {
	const noEnd = "a double quote has no end"

	for _, tc := range []struct {
		in   string
		want []string
		err  string
	}{
		{"", nil, ""},
		{" \t", nil, ""},
		{`a b "c d"`, []string{"a", "b", "c d"}, ""},
		{`"a b c" d`, []string{"a b c", "d"}, ""},
		{`"a"  b`, []string{"a", "b"}, ""},
		{`""`, []string{""}, ""},
		{`x"y z"w`, []string{"xy zw"}, ""},
		{`x="y",z w`, []string{"x=y,z", "w"}, ""},
		{"\" a  \tb \" c", []string{" a  \tb ", "c"}, ""},
		{"\"\xff b\" \xff", []string{"\xff b", "\xff"}, ""},
		{`"`, nil, noEnd},
		{`a "b c`, nil, noEnd},
		{`"a b" c" d`, nil, noEnd},
	} {
		got, err := fieldsQuoteEscape(tc.in)
		if diff := cmp.Diff(tc.want, got); diff != "" {
			t.Errorf("%s: fields (-want +got):\n%s", tc.in, diff)
		}
		if err == nil && tc.err != "" || err != nil && err.Error() != tc.err {
			t.Errorf("%s: error %v, want %q", tc.in, err, tc.err)
		}
	}
}

func TestLookupVLAN(t *testing.T) {
	setupClearVLANsBlacklist(t)
	cliTMesh(t)
	ns := cliTNamespace(t, "lookup-vlan")

	if _, err := lookupVLAN(ns.Name, ""); err == nil || err.Error() != "VLAN must be non-empty string" {
		t.Errorf("empty alias: error %v", err)
	}

	runCmdOK(t, ns, "vlans range 200 201")

	for range 2 {
		if vlan, err := lookupVLAN(ns.Name, "foo"); err != nil || vlan != 200 {
			t.Errorf("foo = %v, %v; want 200", vlan, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(*f_base, "vlans"))
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{"Alias", "VLAN", "lookup-vlan//foo", "200"}, strings.Fields(string(b))); diff != "" {
		t.Errorf("vlans file (-want +got):\n%s", diff)
	}

	if vlan, err := lookupVLAN(ns.Name, "bar"); err != vlans.ErrOutOfVLANs {
		t.Errorf("bar in a full range = %v, %v; want %v", vlan, err, vlans.ErrOutOfVLANs)
	}
}

func TestRecoverVLANsErrors(t *testing.T) {
	// Bug: the first bad row ended the recovery and the daemon.
	for _, tc := range []struct{ name, row, want string }{
		{"one column", "foo//a", `skipping row "foo//a" of the vlans file: expected exactly two columns in vlans file: got 1`},
		{"empty row", "", `skipping row "" of the vlans file: expected exactly two columns in vlans file: got 0`},
		{"not a number", "foo//a x", `skipping row "foo//a x" of the vlans file: invalid VLAN ID x for alias foo//a provided in vlans file`},
		{"no such VLAN", "foo//a 5000", `skipping row "foo//a 5000" of the vlans file: unable to add VLAN alias foo//a (ID 5000): invalid VLAN`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupClearVLANsBlacklist(t)
			logged := cliTLog(t)
			cliTWrite(t, *f_base, "vlans", "Alias VLAN\n"+tc.row+"\nfoo//good 102\n")

			if err := recoverVLANs(); err != nil {
				t.Errorf("recoverVLANs() = %v, want nil", err)
			}
			if n := logged(tc.want); n != 1 {
				t.Errorf("%d messages with %q, want 1", n, tc.want)
			}
			if diff := cmp.Diff([][]string{{"foo//good", "102"}}, vlans.Tabular("")); diff != "" {
				t.Errorf("aliases (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("long line", func(t *testing.T) {
		setupClearVLANsBlacklist(t)
		cliTWrite(t, *f_base, "vlans", "Alias VLAN\n"+strings.Repeat("x", 70000))

		wantErr(t, recoverVLANs(), "unable to process vlans file: bufio.Scanner: token too long")
	})

	t.Run("base is a file", func(t *testing.T) {
		setupClearVLANsBlacklist(t)
		*f_base = cliTWrite(t, *f_base, "file", "")

		wantErr(t, recoverVLANs(), "unable to open vlans file")
	})
}

func TestPPMToPNG(t *testing.T) {
	src := []byte("P6\n4 2\n255\n" + strings.Repeat("\xff\x00\x00", 8))

	for _, tc := range []struct {
		max  int
		want image.Point
	}{
		{0, image.Pt(4, 2)},
		{2, image.Pt(2, 1)},
	} {
		b, err := ppmToPng(src, tc.max)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		if got := img.Bounds().Size(); got != tc.want {
			t.Errorf("max %d: size = %v, want %v", tc.max, got, tc.want)
		}
		if got := color.RGBAModel.Convert(img.At(0, 0)); got != (color.RGBA{R: 255, A: 255}) {
			t.Errorf("max %d: pixel = %v, want red", tc.max, got)
		}
	}

	if _, err := ppmToPng([]byte("junk"), 0); err != image.ErrFormat {
		t.Errorf("junk: error %v, want %v", err, image.ErrFormat)
	}
}

func TestHumanReadableBytes(t *testing.T) {
	for b, want := range map[int64]string{
		0:             "0 B",
		1023:          "1023 B",
		1024:          "1.0 KiB",
		1536 << 20:    "1.5 GiB",
		math.MaxInt64: "8.0 EiB",
	} {
		if got := humanReadableBytes(b); got != want {
			t.Errorf("humanReadableBytes(%d) = %q, want %q", b, got, want)
		}
	}
}

func TestMarshal(t *testing.T) {
	logged := cliTLog(t)

	if got := marshal(nil); got != "" {
		t.Errorf("marshal(nil) = %q, want no text", got)
	}
	if got := marshal([]int{1, 2}); got != "[1,2]" {
		t.Errorf("marshal = %q, want [1,2]", got)
	}
	if n := logged("unable to marshal"); n != 0 {
		t.Errorf("%d errors were logged, want none", n)
	}

	if got := marshal(make(chan int)); got != "" || logged("unable to marshal") != 1 {
		t.Errorf("marshal of a channel = %q with %d errors in the log, want no text and 1", got, logged("unable to marshal"))
	}
}

func TestWriteReadInt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n")

	_, err := readInt(path)
	wantErr(t, err, "unable to read "+path)

	if err := writeInt(path, -5); err != nil {
		t.Fatal(err)
	}
	if got, err := readInt(path); err != nil || got != -5 {
		t.Errorf("readInt = %v, %v; want -5", got, err)
	}

	cliTWrite(t, filepath.Dir(path), "n", " x\n")
	_, err = readInt(path)
	wantErr(t, err, "expected int from "+path+", not `x`")
}

func TestCheckPath(t *testing.T) {
	base := cliTFiles(t)
	sub := cliTWrite(t, base, "sub", "")
	logged := cliTLog(t)

	for _, tc := range []struct {
		in, want string
		warnings int
	}{
		{"sub", sub, 0},
		{sub, sub, 0},
		{"none", filepath.Join(base, "none"), 1},
	} {
		if got := checkPath(tc.in); got != tc.want {
			t.Errorf("checkPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if n := logged("file does not exist"); n != tc.warnings {
			t.Errorf("checkPath(%q): %d warnings, want %d", tc.in, n, tc.warnings)
		}
	}
}

func TestWildcardAndReserved(t *testing.T) {
	for _, tc := range []struct {
		names map[string]bool
		want  bool
	}{
		{nil, false},
		{map[string]bool{"foo": true}, false},
		{map[string]bool{Wildcard: true}, true},
		{map[string]bool{Wildcard: true, "foo": true}, true},
	} {
		if got := hasWildcard(tc.names); got != tc.want {
			t.Errorf("hasWildcard(%v) = %v, want %v", tc.names, got, tc.want)
		}
	}

	for name, want := range map[string]bool{Wildcard: true, "foo": false, "": false} {
		if got := isReserved(name); got != want {
			t.Errorf("isReserved(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestUnreachable(t *testing.T) {
	if err := unreachable(); !regexp.MustCompile(`^unreachable .*/misc_logic_test\.go:\d+, please report\.$`).MatchString(err.Error()) {
		t.Errorf("unreachable() = %q, want the file and the line of the caller", err)
	}
}

func TestRandomMACNoUsablePrefix(t *testing.T) {
	old := validMACPrefix
	validMACPrefix = [][3]byte{{1, 0, 0}} // multicast
	t.Cleanup(func() { validMACPrefix = old })

	if mac, err := randomMac(); err == nil || err.Error() != "no usable MAC generated in 100 attempts" {
		t.Errorf("randomMac() = %q, %v; want an error", mac, err)
	}
}

func TestWgetErrors(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	// a port that refuses connections
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := "http://" + ln.Addr().String()
	ln.Close()

	dir := t.TempDir()
	file := cliTWrite(t, dir, "file", "")

	wantErr(t, wget(srv.URL, filepath.Join(file, "x")), "not a directory")
	wantErr(t, wget(refused, filepath.Join(dir, "x")), "connection refused")

	if diff := cmp.Diff([]string{"file"}, cliTDir(t, dir)); diff != "" {
		t.Errorf("files (-want +got):\n%s", diff)
	}
}

func TestSaveFile(t *testing.T) {
	dir := t.TempDir()
	logs := nsTLog(t, log.WARN)

	path := filepath.Join(dir, "state")
	saveFile(path, "first")
	// WriteFile gives the mode that the umask permits
	ref := filepath.Join(t.TempDir(), "ref")
	if err := os.WriteFile(ref, nil, 0o664); err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(ref)
	if err != nil {
		t.Fatal(err)
	}

	for i, mode := range []os.FileMode{want.Mode(), 0o600, 0o666} {
		if i > 0 {
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
		}
		text := strings.Repeat("x", 3-i)
		saveFile(path, text)

		if b, err := os.ReadFile(path); err != nil || string(b) != text {
			t.Errorf("file = %q, %v; want %q", b, err, text)
		}
		if fi, err := os.Stat(path); err != nil || fi.Mode() != mode {
			t.Errorf("file = %v, %v; want the mode %v", fi, err, mode)
		}
	}

	// VMs and commands write the same file at the same time
	nsTRace(func(int) { saveFile(path, "a") }, func(int) { saveFile(path, "b") })
	if b, err := os.ReadFile(path); err != nil || string(b) != "a" && string(b) != "b" {
		t.Errorf("file = %q, %v; want a or b", b, err)
	}
	if diff := cmp.Diff([]string{"state"}, cliTDir(t, dir)); diff != "" {
		t.Errorf("files (-want +got):\n%s", diff)
	}
	if got := logs.String(); got != "" {
		t.Errorf("log = %q, want nothing", got)
	}
}

// Bug: a write that failed, such as on a full disk, ended minimega and left an
// empty file.
func TestSaveFileFails(t *testing.T) {
	check := func(t *testing.T, path, data, cause string) {
		t.Helper()

		logs := nsTLog(t, log.ERROR)
		saveFile(path, data)
		if got := logs.String(); !strings.Contains(got, "write "+path+" failed: ") || !strings.Contains(got, cause) {
			t.Errorf("log = %q, want an error for %v with %q", got, path, cause)
		}
	}

	t.Run("no folder", func(t *testing.T) {
		dir := t.TempDir()
		check(t, filepath.Join(dir, "gone", "state"), "new", "no such file or directory")
		if diff := cmp.Diff([]string(nil), cliTDir(t, dir)); diff != "" {
			t.Errorf("files (-want +got):\n%s", diff)
		}
	})

	t.Run("folder", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "state")
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
		cliTWrite(t, path, "file", "old")

		check(t, path, "new", "file exists")
		if b, err := os.ReadFile(filepath.Join(path, "file")); err != nil || string(b) != "old" {
			t.Errorf("file in the folder = %q, %v; want %q", b, err, "old")
		}
		if diff := cmp.Diff([]string{"state"}, cliTDir(t, dir)); diff != "" {
			t.Errorf("files (-want +got):\n%s", diff)
		}
	})

	t.Run("full disk", func(t *testing.T) {
		testenv.RequirePrivileged(t)

		const size = 1 << 20
		dir := t.TempDir()
		if err := syscall.Mount("tmpfs", dir, "tmpfs", 0, fmt.Sprintf("size=%d", size)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := syscall.Unmount(dir, 0); err != nil {
				t.Error(err)
			}
		})
		path := cliTWrite(t, dir, "state", "old")

		check(t, path, strings.Repeat("x", 2*size), "no space left on device")
		if b, err := os.ReadFile(path); err != nil || string(b) != "old" {
			t.Errorf("file has %d bytes, error %v; want %q", len(b), err, "old")
		}
		if diff := cmp.Diff([]string{"state"}, cliTDir(t, dir)); diff != "" {
			t.Errorf("files (-want +got):\n%s", diff)
		}
	})
}
