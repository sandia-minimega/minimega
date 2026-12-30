// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build live

package docs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/tests/live/harness"
)

// docsScript is one example script of the documentation that the live guest
// image can run as written.
type docsScript struct {
	// path below doc/content
	path string
	// namespace to run the script in, for a script that names none
	namespace string
	// namespaces to clear when the script ends
	clear []string
	// commands to run before the script
	before []string
	// text that the output of the script must contain
	want []string
	// regular expressions that the output of the script must match
	match []string
	// smallest number of pings in the output that got all replies
	pings int
	// check of the experiment that the script leaves, for a script that
	// prints nothing to compare
	check func(t *testing.T)
	// commands to run when the script ends, before the namespaces are cleared
	after []string
}

// docsScripts lists the scripts to run. The images group runs chapter 17 and
// the mesh group chapter 20. Chapter 18 needs the Android SDK.
var docsScripts = func() []docsScript {
	chapters := []docsScript{
		{path: "02-images", want: []string{"client-test | RUNNING | true", "router-test | RUNNING | true"}},
		{path: "03-router-sandwich", want: []string{"router | RUNNING | [net_left"}},
		{path: "04-vms", want: []string{"vm-left | PAUSED", "vm-right | QUIT", `spare2 | RUNNING | {"role":"spare"}`}},
		{path: "05-miniweb", want: []string{"vm-right | RUNNING"}, check: docsScreenshots},
		{path: "06-networking", pings: 1, want: []string{"vm-right | [disconnected]", "vm-left | [0: loss 25]"}},
		{path: "07-routers", pings: 4, want: []string{"right.sandwich (10.0.1.10)", harness.PingLost}},
		{path: "08-cc", pings: 1, want: []string{"10.0.1.1:22 | pass", "hello from cc", "vm-left | sleep 600"}},
		{path: "09-save-replay-cleanup", want: []string{"vm-left | completed", "saved/vm-left.state"}},
		{path: "11-traffic", want: []string{"<h1>protonuke</h1>", "protonuke -serve -http -https -smtp"}},
		{path: "12-capture", pings: 1, want: []string{"pcap | vm-left:0", "10.0.0.10:0", "ICMP echo request, id", "seq 0,"}},
		{path: "13-vnc", want: []string{"KeyEvent,true,Return", "vm-right | playback kb"}},
		{path: "14-runtime-changes", pings: 3, want: []string{harness.PingLost, "[0: loss 25 delay 100ms]", "vm-right | /tmp/minimega/files/lab.iso", "usb.img"}},
		{path: "15-plumbing", want: []string{"the sandwich says hello", "sandwich//tagged | round-robin"}},
		{path: "16-namespaces", pings: 1, want: []string{"vm-left | RUNNING | [net_left"}},
		{
			path: "19-specialty-guests",
			want: []string{"vm-left | RUNNING | /tmp/minimega/swtpm/vm-left/swtpm-sock"},
			match: []string{
				`"return":\{[^\n]*"status":"running"`,
				// the output of ls for a character device
				`(?m)^crw\S+ .* 10, +224 .* /dev/tpm0$`,
			},
			check: docsModprobe,
			after: []string{`shell sh -c "kill $(pidof swtpm)"`},
		},
	}

	for i := range chapters {
		chapters[i].path = "training/miniclass/scripts/" + chapters[i].path + ".mm"
		chapters[i].clear = []string{"sandwich", "sandwich2"}
	}

	return append(chapters,
		docsScript{
			path:   "training/miniclass/scripts/21-automation.py",
			before: []string{"clear namespace sandwich"},
			clear:  []string{"sandwich"},
			match: []string{
				`(?m)^router +RUNNING +\[net_left \(\d+\), net_right \(\d+\)\] +\[.*10\.0\.[01]\.1\b.*\]$`,
				`(?m)^vm-left +RUNNING +\[net_left \(\d+\)\] +\[10\.0\.0\.\d+\]$`,
				`(?m)^vm-right +RUNNING +\[net_right \(\d+\)\] +\[10\.0\.1\.\d+\]$`,
			},
		},
		// nat.mm names dnsmasq server 0, the first one since minimega started,
		// so it runs before each script that starts a dnsmasq
		docsScript{
			path:      "articles/networking/nat.mm",
			namespace: docsNATNamespace,
			clear:     []string{docsNATNamespace},
			// a host that forwards nothing, so that the ping of the check needs
			// each rule of the script
			before: []string{
				"shell sysctl -w net.ipv4.ip_forward=0",
				"shell iptables -P FORWARD DROP",
			},
			check: docsNAT,
			after: []string{
				"dnsmasq kill all",
				"shell iptables -t nat -D POSTROUTING -o eth0 -j MASQUERADE",
				"shell iptables -D FORWARD -i eth0 -o nat0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT",
				"shell iptables -D FORWARD -i nat0 -o eth0 -j ACCEPT",
				"namespace " + docsNATNamespace + " tap delete nat0",
				// the values of a new Docker container
				"shell iptables -P FORWARD ACCEPT",
				"shell sysctl -w net.ipv4.ip_forward=1",
			},
		},
		docsScript{
			path:      "articles/quickstart/quickstart.mm",
			namespace: "docs-quickstart",
			clear:     []string{"docs-quickstart"},
			// both VMs get a lease from dnsmasq on the host
			check: docsVMs("docs-quickstart", 2),
			// "clear namespace" does not stop dnsmasq. "kill all" stops each
			// dnsmasq of the host, which is safe: topology.mm starts none.
			after: []string{"dnsmasq kill all"},
		},
		docsScript{
			path:      "articles/capture/mirror.mm",
			namespace: "docs-mirror",
			clear:     []string{"docs-mirror"},
			// the agents of A and B run the two commands of the script
			check: docsCommands("docs-mirror", 2),
		},
	)
}()

// docsCommands returns a check that waits until n cc commands of the
// namespace have a response.
func docsCommands(ns string, n int) func(*testing.T) {
	return func(t *testing.T) {
		harness.Eventually(t, 2*time.Minute, 3*time.Second, func() error {
			resps, err := harness.Raw(".columns id,responses namespace " + ns + " cc commands")
			if err != nil {
				return err
			}

			var got int
			for _, row := range harness.ToRows(resps) {
				if row["responses"] == "1" {
					got++
				}
			}
			if got != n {
				return fmt.Errorf("%d of %d cc commands in namespace %v have a response", got, n, ns)
			}

			return nil
		})
	}
}

// docsVMs returns a check that waits until n VMs of the namespace have a
// connected agent and an address in 10.0.0.0/24.
func docsVMs(ns string, n int) func(*testing.T) {
	return func(t *testing.T) {
		harness.Eventually(t, 2*time.Minute, 3*time.Second, func() error {
			resps, err := harness.Raw(".columns name,cc_active,ip namespace " + ns + " vm info")
			if err != nil {
				return err
			}

			var got int
			for _, row := range harness.ToRows(resps) {
				if row["cc_active"] == "true" && strings.HasPrefix(row["ip"], "[10.0.0.") {
					got++
				}
			}
			if got != n {
				return fmt.Errorf("%d of %d VMs in namespace %v have an agent and an address", got, n, ns)
			}

			return nil
		})
	}
}

// docsNATNamespace is the namespace that nat.mm runs in.
const docsNATNamespace = "docs-nat"

// docsNAT checks that a VM on the network that nat.mm leaves reaches the
// Docker gateway, which has no route to the VM: an answer needs the NAT.
func docsNAT(t *testing.T) {
	harness.InNamespace(t, docsNATNamespace)

	for _, cmd := range []string{
		"vm config kernel miniccc.kernel",
		"vm config initrd miniccc.initrd",
		"vm config memory 384",
		"vm launch kvm nat-client",
		"vm start all",
	} {
		harness.MustRun(t, cmd)
	}
	docsVMs(docsNATNamespace, 1)(t)

	out, err := harness.InContainer(t, "ip", "-4", "route", "show", "default", "dev", "eth0")
	if err != nil {
		t.Fatalf("the default route of the minimega host: %v: %v", err, out)
	}
	fields := strings.Fields(out)
	if len(fields) < 3 || fields[1] != "via" {
		t.Fatalf("the minimega host has no gateway on eth0: %q", out)
	}
	gateway := fields[2]

	guest := harness.CCOK(t, "nat-client", "ip route show default && ping -c 3 -W 5 "+gateway)
	if !strings.HasPrefix(guest, "default via 10.0.0.1 ") {
		t.Errorf("the default route of the VM is not 10.0.0.1:\n%v", guest)
	}

	until("dnsmasq configure 0 options", rows(1, harness.Row{"option": "option:router,10.0.0.1"}))(t)
	until("dnsmasq configure 0 dns upstream", rows(1, harness.Row{"upstream server": "192.168.1.1"}))(t)
}

// docsModprobe checks that "modprobe tpm_tis" of chapter 19 passed in the guest.
func docsModprobe(t *testing.T) {
	harness.InNamespace(t, "sandwich")

	for _, row := range harness.MustTable(t, "cc commands") {
		if row["command"] != "[modprobe tpm_tis]" {
			continue
		}
		if code := harness.MustText(t, "cc exitcode "+row["id"]+" vm-left"); code != "0" {
			t.Errorf("modprobe tpm_tis has exit code %q on vm-left, want 0", code)
		}
		return
	}
	t.Error("cc commands does not list modprobe tpm_tis")
}

// docsBudget limits the total time of the scripts: a broken guest image would
// use all of the time of the job.
const docsBudget = 30 * time.Minute

// testDocsScripts runs example scripts from the documentation as a reader
// would. The live guest image stands in for the course images that they name.
func testDocsScripts(t *testing.T) {
	docs := docsDir(t)

	stageDocsImages(t)

	deadline := time.Now().Add(docsBudget)

	for _, s := range docsScripts {
		name := strings.TrimSuffix(filepath.Base(s.path), filepath.Ext(s.path))

		t.Run(name, func(t *testing.T) {
			if time.Now().After(deadline) {
				t.Fatalf("the scripts before this one used the %v budget", docsBudget)
			}

			_, err := harness.RunScript(t, harness.Script{
				Path:      filepath.Join(docs, s.path),
				Namespace: s.namespace,
				Before:    s.before,
				Want:      s.want,
				Match:     s.match,
				Pings:     s.pings,
				After:     s.after,
				Clear:     s.clear,
			})
			if s.check != nil && err == nil {
				s.check(t)
			}
		})
	}
}

// stageDocsImages puts the live guest image in the files directory under the
// image names of the course, and makes the ISO that chapter 14 expects.
func stageDocsImages(t *testing.T) {
	t.Helper()

	harness.StageCourseImages(t)

	iso := filepath.Join(harness.MMFiles, "lab.iso")
	if err := os.WriteFile(iso, make([]byte, 1<<20), 0644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(iso) })
}
