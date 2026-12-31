package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func writeConf(t *testing.T, s string) string {
	p := filepath.Join(t.TempDir(), "powerbot.conf")
	if err := os.WriteFile(p, []byte(s), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadConfigShortLines(t *testing.T) {
	for _, line := range []string{
		"node n1",
		"node n1 pdu1",
		"node n1 pdu1 3 10.0.0.5",
		"node n1 pdu1 3 10.0.0.5 user",
		"ipmi",
	} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%q: readConfig panicked: %v", line, r)
				}
			}()
			if _, err := readConfig(writeConf(t, line+"\n")); err == nil {
				t.Errorf("%q: expected a config error, got nil", line)
			}
		}()
	}
}

func TestReadConfigValidNodes(t *testing.T) {
	c, err := readConfig(writeConf(t, "ipmi /usr/bin/ipmitool\nnode n1 pdu1 3\nnode n2 pdu1 4 10.0.0.5 u p\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.nodes) != 2 || c.ipmiPath != "/usr/bin/ipmitool" || c.ipmis["n2"].password != "p" {
		t.Errorf("unexpected config: %+v", c)
	}
}

func TestReadConfigBadLoglevel(t *testing.T) {
	if _, err := readConfig(writeConf(t, "loglevel verbos\nnode n1 pdu1 3\n")); err == nil {
		t.Error("bad loglevel accepted with nil error")
	}
}

// A malformed node line must not echo its IPMI password into the error,
// which main passes to log.Fatal (stderr/syslog).
func TestReadConfigErrorHidesPassword(t *testing.T) {
	_, err := readConfig(writeConf(t, "node n1 pdu1 3 10.0.0.5 admin s3cret extra\n"))
	if err == nil {
		t.Fatal("expected a config error for an 8-field node line")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error leaks the password: %v", err)
	}
}

// Bug: powerbot said nothing about a config line that it did not use.
func TestReadConfigSkippedLines(t *testing.T) {
	ring := log.NewRing(16)
	log.AddLogRing(t.Name(), ring, log.ERROR)
	defer log.DelLogger(t.Name())

	c, err := readConfig(writeConf(t, "# a comment\n#another\n\ndevice p1 servertech pdu 23 admn\ndevcie p2 servertech pdu 23 admn boofhead\ndevice p3 servertech pdu 23 admn boofhead\nprefix n\nloglevel\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.devices["p3"]; !ok || len(c.devices) != 1 || c.prefix != "n" {
		t.Errorf("config = %+v, want the device p3 and the prefix n", c)
	}
	got := strings.Join(ring.Dump(), "")
	for _, want := range []string{
		"line 4 is ignored: device requires <name> <type> <host> <port> <username> <password>, got 6 fields",
		"line 5 is ignored: unknown keyword",
		"line 8 is ignored: loglevel requires a level",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("log = %q, want %q", got, want)
		}
	}
	if n := len(ring.Dump()); n != 3 {
		t.Errorf("%d log lines, want 3: %q", n, got)
	}
}

// The whole config, and the devices of a node with two power supplies.
func TestReadConfig(t *testing.T) {
	c, err := readConfig(writeConf(t, "prefix n\nloglevel error\ndevice p1 servertech pdu 23 admn boofhead\ndevice p2 tripplite 10.0.0.2 5214 admn boofhead\n"+
		"node n1 p1 .AA1\nnode n1 p2 4\nnode n2 p1 .AA2 10.0.0.5 u p\nnode n3 NA NA\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		nodes: []string{"n1", "n1", "n2", "n3"},
		devices: map[string]Device{
			"p1": {name: "p1", host: "pdu", port: "23", pdutype: "servertech", username: "admn", password: "boofhead", outlets: map[string]string{"n1": ".AA1", "n2": ".AA2"}},
			"p2": {name: "p2", host: "10.0.0.2", port: "5214", pdutype: "tripplite", username: "admn", password: "boofhead", outlets: map[string]string{"n1": "4"}},
		},
		ipmiPath: "ipmitool",
		ipmis:    map[string]IPMIData{"n2": {ip: "10.0.0.5", node: "n2", username: "u", password: "p"}},
		prefix:   "n",
	}
	if diff := cmp.Diff(want, c, cmp.AllowUnexported(Config{}, Device{}, IPMIData{})); diff != "" {
		t.Errorf("config (-want +got):\n%s", diff)
	}

	setVar(t, &config, c)
	devs, skipped := findOutletsAndDevs([]string{"n1", "n2", "n3", "n4"})
	if diff := cmp.Diff(want.devices, devs, cmp.AllowUnexported(Device{})); diff != "" {
		t.Errorf("devices (-want +got):\n%s", diff)
	}
	if want := []string{"n3", "n4"}; !slices.Equal(skipped, want) {
		t.Errorf("skipped = %q, want %q", skipped, want)
	}
}

// An error stops powerbot, and it names the line.
func TestMainConfigErrors(t *testing.T) {
	for conf, want := range map[string]string{
		"prefix\n":                          "must specify a prefix",
		"\nnode n1 p1\n":                    "line 2: node requires",
		"loglevel verbose\n":                "bad loglevel",
		strings.Repeat("x", 1<<16+1) + "\n": "token too long",
	} {
		if status, _, stderr := powerbot(t, conf, "status"); status != 1 || !strings.Contains(stderr, want) {
			t.Errorf("%.20q: exit status %d, stderr %q, want 1 and %q", conf, status, stderr, want)
		}
	}
	if status, _, stderr := powerbot(t, "", "-config", "/nosuch"); status != 1 || !strings.Contains(stderr, "open /nosuch: no such file") {
		t.Errorf("no config file: exit status %d, stderr %q", status, stderr)
	}
}

// No config is a panic, and no node gets lost.
func FuzzReadConfig(f *testing.F) {
	log.DelLogger("stderr")
	f.Add("prefix n\ndevice p1 servertech pdu 23 u p\nnode n1 p1 .AA1 10.0.0.5 u p\nipmi /bin/ipmitool\n# end")
	f.Add("node a b\nloglevel\ndevice")
	path := filepath.Join(f.TempDir(), "powerbot.conf")
	f.Fuzz(func(t *testing.T, text string) {
		if strings.Contains(text, "loglevel") {
			return // it changes the loggers of the process
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := readConfig(path)
		if err != nil {
			return
		}
		for name, d := range c.devices {
			for node := range d.outlets {
				if d.name != name || !slices.Contains(c.nodes, node) {
					t.Errorf("device %q: %+v, nodes %q", name, d, c.nodes)
				}
			}
		}
		for node := range c.ipmis {
			if !slices.Contains(c.nodes, node) {
				t.Errorf("IPMI data of %q, nodes %q", node, c.nodes)
			}
		}
	})
}
