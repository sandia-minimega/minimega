// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func TestPlumbCommands(t *testing.T) {
	testenv.RequireCommands(t, "tr")
	meshTStart(t)
	ns, other := cliTNamespace(t, "mesh-plumb"), cliTNamespace(t, "plumb-other")
	longer := cliTNamespace(t, "my-mesh-plumb")

	// the plumber removes a pipeline after its last element ends
	check := func(when string, want ...string) {
		t.Helper()

		polltest.Until(t, fmt.Sprintf("the pipelines are %q %s", want, when), func() bool {
			var got []string
			for _, row := range runCmdOK(t, ns, "plumb")[0].Tabular {
				got = append(got, strings.Join(row, "|"))
			}
			return slices.Equal(got, want)
		})
	}

	runCmdOK(t, ns, "plumb mesh-a mesh-b")
	runCmdOK(t, ns, "plumb plumb-other//x mesh-b mesh-c")
	runCmdOK(t, other, "plumb mesh-a mesh-b")
	// Bug: plumb also showed the pipelines of a namespace whose name ends the same.
	runCmdOK(t, longer, "plumb mesh-a mesh-b")
	const first, second = "mesh-plumb//mesh-a mesh-plumb//mesh-b", "plumb-other//x mesh-plumb//mesh-b mesh-plumb//mesh-c"
	check("after three starts", first, second)
	if diff := cmp.Diff([]string{"pipeline"}, runCmdOK(t, ns, "plumb")[0].Header); diff != "" {
		t.Errorf("header (-want +got):\n%s", diff)
	}

	if got, want := runCmdErr(t, ns, "clear plumb mesh-plumb//zz"), "no such pipeline: [mesh-plumb//zz]"; got != want {
		t.Errorf("clear of an unknown pipeline: error %q, want %q", got, want)
	}
	runCmdOK(t, ns, "clear plumb "+first)
	check("after the clear of one", second)

	// Bug: clear plumb did not add the namespace to the pipes, as plumb does.
	// The text that plumb lists has no quotes, and it still works.
	const third = "mesh-plumb//mesh-a tr a b mesh-plumb//mesh-b"
	for _, name := range []string{`mesh-a "tr a b" mesh-b`, third} {
		runCmdOK(t, ns, `plumb mesh-a "tr a b" mesh-b`)
		check("after a new start", third, second)
		runCmdOK(t, ns, "clear plumb "+name)
		check("after the clear of "+name, second)
	}
	// Plumb accepts these quotes, so the pipe must get the namespace.
	runCmdOK(t, ns, `plumb 'a"b c"d"e' mesh-b`)
	check("after a pipe with three quotes", `mesh-plumb//a"b c"d"e mesh-plumb//mesh-b`, second)
	runCmdOK(t, ns, `clear plumb 'a"b c"d"e' mesh-b`)
	check("after the clear of the pipe with three quotes", second)
	if got := fqnsPipeline(ns, []string{`"tr" "a b"c"`}); got[0] != `"tr" "a b"c"` {
		t.Errorf("program with five quotes = %s, want no namespace", got[0])
	}
	if got, want := runCmdErr(t, ns, "clear plumb mesh-a mesh-b"), "no such pipeline: [mesh-a mesh-b]"; got != want {
		t.Errorf("clear of a pipeline of another namespace: error %q, want %q", got, want)
	}
	check("after the clear that failed", second)

	runCmdOK(t, ns, "clear plumb")
	check("after the clear")
}

func TestPipeCommands(t *testing.T) {
	testenv.RequireCommands(t, "tr")
	meshTStart(t)
	ns, other := cliTNamespace(t, "mesh-pipe"), cliTNamespace(t, "pipe-other")
	longer := cliTNamespace(t, "my-mesh-pipe")
	logs := meshTLog(t, log.DEBUG)

	check := func(when string, want ...string) {
		t.Helper()

		var got []string
		for _, row := range runCmdOK(t, ns, "pipe")[0].Tabular {
			got = append(got, strings.Join(row, "|"))
		}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("pipes after %q (-want +got):\n%s", when, diff)
		}
	}
	run := func(cmd string, want ...string) {
		t.Helper()

		runCmdOK(t, ns, cmd)
		check(cmd, want...)
	}

	runCmdOK(t, other, "pipe q mode random")
	// Bug: pipe also showed the pipes of a namespace whose name ends the same.
	runCmdOK(t, longer, "pipe q mode random")
	want := []string{"name", "mode", "readers", "writers", "count", "via", "previous"}
	if diff := cmp.Diff(want, runCmdOK(t, ns, "pipe")[0].Header); diff != "" {
		t.Errorf("header (-want +got):\n%s", diff)
	}
	run("pipe p mode round-robin", "mesh-pipe//p|round-robin|0|0|0||")
	run("pipe p mode random", "mesh-pipe//p|random|0|0|0||")
	run("pipe p mode all", "mesh-pipe//p|all|0|0|0||")
	run("pipe p mode random", "mesh-pipe//p|random|0|0|0||")
	run("clear pipe p mode", "mesh-pipe//p|all|0|0|0||")
	run("pipe p via tr a-z A-Z", "mesh-pipe//p|all|0|0|0|tr a-z A-Z|")

	r := plumber.NewReader("mesh-pipe//p")
	defer r.Close()
	send := func(data, want string) {
		t.Helper()

		runCmdOK(t, ns, "pipe p "+data)
		polltest.Within(t, "a read of the pipe", func() {
			if got := <-r.C; got != want+"\n" {
				t.Errorf("the reader got %q, want %q and a line break", got, want)
			}
		})
	}
	send("one", "ONE")
	check("the first write", "mesh-pipe//p|all|1|0|1|tr a-z A-Z|one")
	run("clear pipe p via", "mesh-pipe//p|all|1|0|1||one")
	send("two", "two")
	check("the second write", "mesh-pipe//p|all|1|0|2||two")

	for _, tc := range []struct {
		cmd, data string
		logged    bool
	}{
		{"pipe p log true", "three", true},
		{"pipe p log false", "four", false},
		{"pipe p log true", "five", true},
		{"clear pipe p log", "six", false},
	} {
		runCmdOK(t, ns, tc.cmd)
		send(tc.data, tc.data)
		if got := strings.Contains(logs(), "pipe mesh-pipe//p: "+tc.data); got != tc.logged {
			t.Errorf("after %q: the value is in the log: %v, want %v", tc.cmd, got, tc.logged)
		}
	}

	if got, want := runCmdErr(t, ns, "clear pipe zz"), "no such pipe: mesh-pipe//zz"; got != want {
		t.Errorf("clear of an unknown pipe: error %q, want %q", got, want)
	}
	runCmdOK(t, ns, "pipe p2 mode random")
	run("clear pipe p", "mesh-pipe//p2|random|0|0|0||")
	run("clear pipe")
}

// "pipe" lists the pipes of each host of the namespace.
func TestPipeOnHosts(t *testing.T) {
	ns := nsTNew(t, "pipehosts")
	net := meshTStart(t)
	meshTHost(t, net, ns, "kn1")
	meshTHost(t, net, ns, "kn2")

	runCmdOK(t, ns, "pipe p mode random")
	plumber.Write("on-kn1//q", "hello")
	polltest.Until(t, "the value is in the pipe", func() bool {
		return slices.ContainsFunc(plumber.Pipes(), func(p *miniplumber.Pipe) bool { return p.NumMessages() == 1 })
	})

	var got []string
	for _, r := range runCmdOK(t, ns, "pipe") {
		for _, row := range r.Tabular {
			got = append(got, r.Host+" "+strings.Join(row, "|"))
		}
	}
	slices.Sort(got)
	want := []string{
		hostname + " pipehosts//p|random|0|0|0||",
		"kn1 on-kn1//p|random|0|0|0||",
		"kn1 on-kn1//q|all|0|0|1||hello",
		"kn2 on-kn2//p|random|0|0|0||",
	}
	slices.Sort(want)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("pipes of each host (-want +got):\n%s", diff)
	}
}

func TestPipeToPeer(t *testing.T) {
	net := meshTStart(t)
	ns := cliTNamespace(t, "mesh-pipe-peer")

	node := net.Join("kn1", nil)
	peer := miniplumber.New(node)
	node.Deliver(peer.Messages)
	t.Cleanup(func() {
		net.Leave("kn1")
		close(peer.Messages)
	})

	r := peer.NewReader("mesh-pipe-peer//p")
	defer r.Close()
	runCmdOK(t, ns, "pipe p hello")
	polltest.Within(t, "a read of the pipe on the peer", func() {
		if got := <-r.C; got != "hello\n" {
			t.Errorf("the reader on the peer got %q, want hello and a line break", got)
		}
	})
}
