// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"text/template"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/testenv"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

func TestDnsmasqCustom(t *testing.T) {
	defer func() {
		dnsmasqData = &Dnsmasq{DHCP: map[string]*Dhcp{}, DNS: map[string][]string{}, RAD: map[string]bool{}}
	}()

	// lines as minimega's router writeConfig quotes them
	for _, cmd := range []string{
		"dnsmasq flush",
		`dnsmasq custom "address=/test.com/1.0.0.1"`,
		`dnsmasq custom "txt-record=a.live,\"x # y \\ z\""`,
	} {
		r, err := minicli.ProcessString(cmd, false)
		if err != nil {
			t.Fatalf("%v: %v", cmd, err)
		}
		for range r {
		}
	}

	want := []string{"address=/test.com/1.0.0.1", `txt-record=a.live,"x # y \ z"`}
	if strings.Join(dnsmasqData.Custom, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got %q, want %q", dnsmasqData.Custom, want)
	}

	var b bytes.Buffer
	if err := template.Must(template.New("dnsmasq").Parse(dnsmasqTmpl)).Execute(&b, dnsmasqData); err != nil {
		t.Fatal(err)
	}
	for _, line := range want {
		if !strings.Contains(b.String(), "\n"+line+"\n") {
			t.Errorf("config missing %q:\n%s", line, b.String())
		}
	}

	r, _ := minicli.ProcessString("dnsmasq flush", false)
	for range r {
	}
	if len(dnsmasqData.Custom) != 0 {
		t.Errorf("flush kept custom lines: %q", dnsmasqData.Custom)
	}
}

// The config file of a router with each dnsmasq command, which dnsmasq accepts.
func TestDnsmasqConfig(t *testing.T) {
	logs := newGuest(t)
	commands(t, `dnsmasq dhcp range 10.0.0.1 10.0.0.2 10.0.0.9
dnsmasq dhcp netmask 10.0.0.1 255.255.255.0
dnsmasq dhcp option router 10.0.0.1 10.0.0.1
dnsmasq dhcp option dns 10.0.0.1 10.0.0.3
dnsmasq dhcp static 10.0.0.1 00:11:22:33:44:55 10.0.0.5
dnsmasq dhcp relay 10.0.1.1 10.0.0.2
dnsmasq dhcp relay 10.0.1.1 10.0.0.3
dnsmasq dhcp static 10.0.2.1 00:11:22:33:44:66 10.0.2.5
dnsmasq dhcp static 10.0.3.1 00:11:22:33:44:77 10.0.3.5
dnsmasq dhcp netmask 10.0.3.1 255.255.255.0
dnsmasq dhcp range 10.0.4.1 10.0.4.2 10.0.4.9
dnsmasq dns 10.0.0.5 h.example
dnsmasq dns fd00::5 h.example
dnsmasq upstream 8.8.8.8
dnsmasq ra 2001:db8::
dnsmasq custom "address=/x.example/10.0.0.6"`)
	dnsmasqConfig()
	wantLog(t, logs, "")

	want := `no-resolv
server=8.8.8.8
dhcp-lease-max=4294967295
dhcp-range=set:10.0.0.1,10.0.0.2,10.0.0.9,255.255.255.0
dhcp-host=set:10.0.0.1,00:11:22:33:44:55,10.0.0.5
dhcp-option = tag:10.0.0.1, option:router, 10.0.0.1
dhcp-option = tag:10.0.0.1, option:dns-server, 10.0.0.3
dhcp-relay=10.0.1.1,10.0.0.2
dhcp-relay=10.0.1.1,10.0.0.3
dhcp-range=set:10.0.2.1,10.0.2.1,static
dhcp-host=set:10.0.2.1,00:11:22:33:44:66,10.0.2.5
dhcp-range=set:10.0.3.1,10.0.3.1,static,255.255.255.0
dhcp-host=set:10.0.3.1,00:11:22:33:44:77,10.0.3.5
dhcp-range=set:10.0.4.1,10.0.4.2,10.0.4.9
host-record=h.example,10.0.0.5,fd00::5
dhcp-range=2001:db8::,ra-names
address=/x.example/10.0.0.6`
	if d := cmp.Diff(strings.Split(want, "\n"), configLines(t, DNSMASQ_CONFIG)); d != "" {
		t.Errorf("config (-want +got):\n%s", d)
	}

	testenv.RequireCommands(t, "dnsmasq")
	if out, err := exec.Command("dnsmasq", "--test", "-C", DNSMASQ_CONFIG).CombinedOutput(); err != nil {
		t.Errorf("dnsmasq --test: %v: %s", err, out)
	}
}

func TestDnsmasqCommit(t *testing.T) {
	logs := newGuest(t)
	calls := fakePrograms(t, "dnsmasq")

	command(t, "dnsmasq commit")
	old := dnsmasqDaemon
	waitCalls(t, calls, []string{"dnsmasq -k -u root"})
	command(t, "dnsmasq commit")
	waitCalls(t, calls, []string{"dnsmasq -k -u root"})
	<-old.ended
	wantLog(t, logs, "")

	for path, want := range map[string]string{
		filepath.Join(t.TempDir(), "gone", "dnsmasq.conf"): "dnsmasq.conf: no such file or directory",
		"/dev/full": "write /dev/full: no space left on device",
	} {
		DNSMASQ_CONFIG = path
		dnsmasqConfig()
		wantLog(t, logs, want)
	}
}

// Bug: each commit left its config files open.
func TestConfigFilesClosed(t *testing.T) {
	newGuest(t)
	// a collection of the garbage also closes the files
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	open := func() (names []string) {
		fds, err := filepath.Glob("/proc/self/fd/*")
		if err != nil {
			t.Fatal(err)
		}
		for _, fd := range fds {
			if name, err := os.Readlink(fd); err == nil && strings.HasSuffix(name, ".conf") {
				names = append(names, filepath.Base(name))
			}
		}
		return names
	}
	dnsmasqConfig()
	birdConfig()
	if got := open(); got != nil {
		t.Errorf("open files: %q", got)
	}
}
