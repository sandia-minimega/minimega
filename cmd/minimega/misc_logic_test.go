// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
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
