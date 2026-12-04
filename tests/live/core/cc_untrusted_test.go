// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build live

package core

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/tests/live/harness"
)

// miniwebPort is the port of miniweb in the minimega container. It is a
// service that only the host of minimega is meant to reach on 127.0.0.1.
const miniwebPort = 9001

// testCCReverseTunnel checks that a guest reaches the destination of a
// "cc rtunnel" that the operator created. minimega connects for a guest only
// to such a destination (see testCCUntrustedClient), so this is the permitted
// case.
func testCCReverseTunnel(t *testing.T) {
	const vm, port = "host-b5", "18001"

	list := func() []harness.Row { return harness.MustTable(t, "cc rtunnel list "+vm) }

	// "cc rtunnel" has no close command, so keep the tunnel of an earlier run
	// on a kept experiment
	if len(list()) == 0 {
		// "cc rtunnel" applies to the clients that match the cc filter
		harness.MustRun(t, "clear cc filter")
		harness.MustRun(t, "cc filter name="+vm)
		_, err := harness.Run(fmt.Sprintf("cc rtunnel %v 127.0.0.1 %v", port, miniwebPort))
		logRun(t, "clear cc filter")
		if err != nil {
			t.Fatal(err)
		}
	}

	rows := list()
	if len(rows) != 1 || rows[0]["src port"] != port || rows[0]["dst"] != "127.0.0.1" || rows[0]["dst port"] != fmt.Sprint(miniwebPort) {
		t.Fatalf("cc rtunnel list %v = %v, want one tunnel from %v to 127.0.0.1:%v", vm, rows, port, miniwebPort)
	}

	out := harness.CCEventually(t, vm, fmt.Sprintf("timeout 10 wget -q -O - http://127.0.0.1:%v/namespaces.json", port), time.Minute)
	if !strings.Contains(out, harness.Namespace) {
		t.Errorf("miniweb through the reverse tunnel answered %q, want the namespace %v", out, harness.Namespace)
	}
}

// testCCUntrustedClient connects to the cc server as a client that is not
// miniccc, as a process in a guest can, and sends values that miniccc never
// sends. The server must not let the client write or read files outside the
// client's own folders, report for another VM, open connections from the host,
// or stop minimega.
func testCCUntrustedClient(t *testing.T) {
	const probe, victim = "ron-probe", "host-b4"

	clients := len(harness.MustTable(t, "cc clients"))

	// The cc server accepts only the UUID of a VM that it knows and that has
	// no connected client. The probe VM has nothing to boot, so no miniccc
	// connects for it.
	removeVM(t, probe)
	harness.MustRun(t, "vm config clone host-a4")
	for _, field := range []string{"kernel", "initrd", "append", "networks", "tags"} {
		harness.MustRun(t, "clear vm config "+field)
	}
	harness.MustRun(t, "vm launch kvm "+probe)
	harness.MustRun(t, "vm launch")
	harness.MustRun(t, "clear vm config")
	// a VM registers with the cc server when it starts
	harness.MustRun(t, "vm start "+probe)

	vms := harness.VMInfo(t)
	uuid, victimUUID := vms[probe]["uuid"], vms[victim]["uuid"]
	if uuid == "" || victimUUID == "" || uuid == victimUUID {
		t.Fatalf("uuid of %v = %q, uuid of %v = %q", probe, uuid, victim, victimUUID)
	}

	_, port, err := net.SplitHostPort(harness.CCAddr)
	if err != nil {
		t.Fatalf("LIVE_CC_ADDR: %v", err)
	}
	// a kept experiment listens already
	if _, err := harness.Run("cc listen " + port); err != nil && !strings.Contains(err.Error(), "already listening") {
		t.Fatal(err)
	}

	// connect returns a new connection as the probe VM. The server takes a
	// moment to remove the client of an earlier connection.
	connect := func(t *testing.T) *harness.RonPeer {
		t.Helper()

		var p *harness.RonPeer
		harness.Eventually(t, time.Minute, time.Second, func() (err error) {
			p, err = harness.DialRonPeer(harness.CCAddr, uuid)
			return err
		})
		t.Cleanup(p.Close)

		return p
	}

	nonce := fmt.Sprint(time.Now().UnixNano())

	t.Run("FileWrite", func(t *testing.T) {
		p := connect(t)

		// an ID that no command has
		const id = 987654321
		responses := filepath.Join(harness.MMFiles, harness.Namespace, "miniccc_responses", fmt.Sprint(id))
		t.Cleanup(func() { os.RemoveAll(responses) })

		// permitted: a file in the response folder of the client
		if err := p.SendFile(id, "tmp/peer.txt", []byte(nonce)); err != nil {
			t.Fatal(err)
		}
		inside := filepath.Join(responses, uuid, "tmp", "peer.txt")
		harness.Eventually(t, 30*time.Second, time.Second, func() error {
			b, err := os.ReadFile(inside)
			if err == nil && string(b) != nonce {
				err = fmt.Errorf("%v = %q, want %q", inside, b, nonce)
			}
			return err
		})

		// not permitted: a name that leaves the response folder
		name := "live-escape-" + nonce
		outside := filepath.Join(harness.MMFiles, name)
		t.Cleanup(func() { os.Remove(outside) })

		if err := p.SendFile(id, "../../../../"+name, []byte(nonce)); err != nil {
			t.Fatal(err)
		}
		closed := p.WaitClosed(15 * time.Second)
		if _, err := os.Stat(outside); err == nil {
			t.Errorf("client wrote %v, which is outside its response folder", outside)
		}
		if !closed {
			t.Errorf("server kept the connection of a client that sent a file name outside its response folder")
		}
	})

	t.Run("FileRequest", func(t *testing.T) {
		p := connect(t)

		// permitted: a file in the files directory
		b, err := p.RequestFile(harness.Namespace+"/topology.mm", 30*time.Second)
		if err != nil || !strings.Contains(string(b), "namespace "+harness.Namespace) {
			t.Errorf("request for topology.mm = %d bytes, %v; want the topology", len(b), err)
		}

		// not permitted: a file of the host outside the files directory
		b, err = p.RequestFile("../../../../../../../../etc/hostname", 30*time.Second)
		if err == nil {
			t.Fatalf("client read /etc/hostname of the minimega host: %q", b)
		}
		if !strings.Contains(err.Error(), "server closed the connection") {
			t.Errorf("request for /etc/hostname: %v; want the server to drop the client", err)
		}
	})

	t.Run("Heartbeat", func(t *testing.T) {
		p := connect(t)

		// a heartbeat that names the UUID of another VM
		key := "live-peer-" + nonce
		if err := p.Heartbeat(victimUUID, map[string]string{key: "set"}); err != nil {
			t.Fatal(err)
		}

		// the tag must go to the VM of the connection
		harness.Eventually(t, 30*time.Second, time.Second, func() error {
			vms := harness.VMInfo(t)
			if strings.Contains(vms[victim]["tags"], key) {
				t.Fatalf("client connected as %v set a tag on %v: %v", probe, victim, vms[victim]["tags"])
			}
			if !strings.Contains(vms[probe]["tags"], key) {
				return fmt.Errorf("tags of %v = %v, want %v", probe, vms[probe]["tags"], key)
			}
			return nil
		})
	})

	t.Run("Tunnel", func(t *testing.T) {
		// the destination must accept connections, or a refusal proves nothing
		if out, err := harness.InContainer(t, "bash", "-c", fmt.Sprintf("exec 3<>/dev/tcp/127.0.0.1/%v", miniwebPort)); err != nil {
			t.Fatalf("no listener on 127.0.0.1:%v in the minimega container: %v: %s", miniwebPort, err, out)
		}

		p := connect(t)

		// no "cc rtunnel" names this destination for the client
		b, err := p.TunnelConnect("127.0.0.1", miniwebPort, []byte("GET /namespaces.json HTTP/1.0\r\n\r\n"), 30*time.Second)
		if err == nil {
			t.Fatalf("minimega connected to its own 127.0.0.1:%v for the client, which read %q", miniwebPort, b)
		}
		if !strings.Contains(err.Error(), "no reverse tunnel") {
			t.Errorf("tunnel request: %v; want the server to refuse the destination", err)
		}
	})

	// last, because each of these messages stopped minimega before it checked
	// them
	t.Run("Malformed", func(t *testing.T) {
		for name, typ := range map[string]harness.RonType{
			"file message without a file":     harness.RonFileMessage,
			"client message without a client": harness.RonClientMessage,
		} {
			p := connect(t)
			if err := p.SendWithoutPayload(typ); err != nil {
				t.Fatal(err)
			}
			if !p.WaitClosed(15 * time.Second) {
				t.Errorf("server kept the connection of a client that sent a %v", name)
			}
		}

		for _, bad := range []string{"not-a-uuid", "../" + uuid} {
			if p, err := harness.DialRonPeer(harness.CCAddr, bad); err == nil {
				p.Close()
				t.Errorf("server accepted a client with the UUID %q", bad)
			}
		}

		if _, err := harness.Text("version"); err != nil {
			t.Fatalf("minimega does not answer after malformed cc messages: %v", err)
		}
	})

	// the clients of the guests are not affected
	harness.Eventually(t, time.Minute, 2*time.Second, func() error {
		if n := len(harness.MustTable(t, "cc clients")); n != clients {
			return fmt.Errorf("cc clients = %d, want %d as before the test", n, clients)
		}
		return nil
	})
	if r := harness.VMInfo(t)[victim]; r["cc_active"] != "true" {
		t.Errorf("%v cc_active = %v", victim, r["cc_active"])
	}
	harness.CCOK(t, victim, "true")
}
