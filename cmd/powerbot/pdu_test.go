// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ziutek/telnet"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	"github.com/sandia-minimega/minimega/v2/internal/testenv"
)

// fakePDU is the telnet server of a PDU on a loopback port.
type fakePDU struct {
	login, prompt string            // the text that asks for the user, and for a command
	reply         map[string]string // the answer to a command, without the prompt
	silent        bool              // accept a connection and send nothing
	closeAt       string            // close the connection at this line
	closeAfter    string            // close the connection after the answer to this command
	delay         time.Duration     // the wait before each prompt for a command
	hold          string            // send the answer to this command with the next one

	host, port string
	wg         sync.WaitGroup

	mu     sync.Mutex
	conns  []net.Conn
	lines  []string // the lines after the login
	closed int      // connections that the client closed after the login
}

func serverTech() *fakePDU { return &fakePDU{login: "Username: ", prompt: "Switched CDU: "} }

func trippLite() *fakePDU { return &fakePDU{login: "login: ", prompt: "$> "} }

// start starts p until the end of the test. The user is "admn", and the
// password is "boofhead".
func (p *fakePDU) start(t *testing.T) *fakePDU {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if p.host, p.port, err = net.SplitHostPort(ln.Addr().String()); err != nil {
		t.Fatal(err)
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.conns = append(p.conns, c)
			p.mu.Unlock()
			p.wg.Add(1)
			go func() {
				defer p.wg.Done()
				defer c.Close()
				p.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		p.mu.Lock()
		for _, c := range p.conns {
			c.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
	})

	return p
}

func (p *fakePDU) serve(c net.Conn) {
	r := bufio.NewReader(c)
	// line reads one line without the telnet commands. Each one has 3 bytes.
	line := func() (string, bool) {
		b, err := r.ReadBytes('\n')
		if err != nil {
			// the end is a reset when the client did not read the last prompt
			if !errors.Is(err, net.ErrClosed) {
				p.mu.Lock()
				p.closed++
				p.mu.Unlock()
			}
			return "", false
		}
		for i := bytes.IndexByte(b, 0xff); i >= 0; i = bytes.IndexByte(b, 0xff) {
			b = slices.Delete(b, i, i+3)
		}
		return strings.TrimRight(string(b), "\r\n"), true
	}

	if p.silent {
		line()
		return
	}

	// a telnet server says first that it echoes
	fmt.Fprintf(c, "\xff\xfb\x01\r\n%s", p.login)
	for {
		user, _ := line()
		fmt.Fprint(c, "Password: ")
		pass, ok := line()
		if !ok {
			return
		}
		if user == "admn" && pass == "boofhead" {
			break
		}
		fmt.Fprintf(c, "\r\nAccess denied\r\n%s", p.login)
	}
	time.Sleep(p.delay)
	fmt.Fprintf(c, "\r\n%s", p.prompt)

	held := ""
	for {
		l, ok := line()
		if !ok {
			return
		}
		p.mu.Lock()
		p.lines = append(p.lines, l)
		p.mu.Unlock()
		if p.closeAt != "" && l == p.closeAt {
			return
		}
		if l == "exit" {
			line() // wait for the end of the connection
			return
		}
		answer := held + p.reply[l] + "\r\n" + p.prompt
		held = ""
		if p.hold != "" && l == p.hold {
			held = answer
			continue
		}
		time.Sleep(p.delay)
		fmt.Fprint(c, answer)
		if p.closeAfter != "" && l == p.closeAfter {
			return
		}
	}
}

// commands returns the sorted lines that the PDU got, without the empty ones.
func (p *fakePDU) commands() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return slices.Sorted(func(yield func(string) bool) {
		for _, l := range p.lines {
			if l != "" && !yield(l) {
				return
			}
		}
	})
}

// device returns the config line for p with the name and the type.
func (p *fakePDU) device(name, pdutype string) string {
	return fmt.Sprintf("device %s %s %s %s admn boofhead\n", name, pdutype, p.host, p.port)
}

// clientClosed waits until the client closed its connection.
func (p *fakePDU) clientClosed(t *testing.T) {
	t.Helper()

	polltest.Until(t, "the client closes the connection", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.closed == 1
	})
}

// connect returns the driver new, connected to p.
func (p *fakePDU) connect(t *testing.T, new func(host, port, user, pass string) (PDU, error)) PDU {
	t.Helper()

	c, err := new(p.host, p.port, "admn", "boofhead")
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// Bug: the logout of a Server Tech PDU panicked when the PDU sent two prompts at the same time.
func TestServerTechTwoPrompts(t *testing.T) {
	p := serverTech()
	p.hold = "on .AA1"
	p.start(t)
	if err := p.connect(t, NewServerTechPDU).On(map[string]string{"n1": ".AA1"}); err != nil {
		t.Error(err)
	}
}

// Bug: a Tripp Lite PDU that did not answer stopped powerbot for good, and powerbot left the connection open.
func TestTrippLiteSilent(t *testing.T) {
	setVar(t, &trippLiteLimit, 50*time.Millisecond)

	p := trippLite()
	p.silent = true
	p.start(t)
	pdu := p.connect(t, NewTrippLitePDU)
	var err error
	polltest.Within(t, "the action", func() { err = pdu.On(map[string]string{"n1": "4"}) })
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("On = %v, want %v", err, os.ErrDeadlineExceeded)
	}
	p.clientClosed(t)
}

// Bug: a PDU that sent telnet options and did not read the answers stopped powerbot for good.
func TestPDUNegotiation(t *testing.T) {
	setVar(t, &telnetLimit, 50*time.Millisecond)
	setVar(t, &trippLiteLimit, 50*time.Millisecond)

	for name, new := range map[string]func(*telnet.Conn) PDU{
		"servertech": func(c *telnet.Conn) PDU { return ServerTechPDU{c: c} },
		"tripplite":  func(c *telnet.Conn) PDU { return TrippLitePDU{c: c} },
	} {
		t.Run(name, func(t *testing.T) {
			// a pipe has no buffer, so the first answer waits for the peer
			client, peer := net.Pipe()
			t.Cleanup(func() { client.Close(); peer.Close() })
			go func() {
				for {
					if _, err := peer.Write([]byte("\xff\xfd\x2a")); err != nil {
						return
					}
				}
			}()

			c, err := telnet.NewConn(client)
			if err != nil {
				t.Fatal(err)
			}
			polltest.Within(t, "the action", func() { err = new(c).On(map[string]string{"n1": "4"}) })
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("On = %v, want %v", err, os.ErrDeadlineExceeded)
			}
		})
	}
}

// Bug: the status left the connection to a Tripp Lite PDU open.
func TestTrippLiteStatus(t *testing.T) {
	p := trippLite()
	p.silent = true
	p.start(t)
	if err := p.connect(t, NewTrippLitePDU).Status(map[string]string{"n1": "4"}); err == nil {
		t.Error("no error for a status that is not implemented")
	}
	p.clientClosed(t)
}

// Bug: nothing limited the wait for the connection.
func TestDialLimit(t *testing.T) {
	setVar(t, &dialLimit, 1)

	p := serverTech().start(t)
	for pdutype, new := range PDUtypes {
		if _, err := new(p.host, p.port, "admn", "boofhead"); !os.IsTimeout(err) {
			t.Errorf("%v: %v, want a timeout", pdutype, err)
		}
	}
}

// Bug: an IPv6 address had to be in brackets.
func TestDialPDUHost(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		testenv.Skipf(t, "no IPv6 loopback address: %v", err)
	}
	defer ln.Close()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	for _, host := range []string{"::1", "[::1]"} {
		c, err := dialPDU(host, port)
		if err != nil {
			t.Errorf("%v: %v", host, err)
			continue
		}
		c.Close()
	}
}

// Bug: an action succeeded when the PDU closed the connection before it answered, and a
// failed login gave the error of the next step.
func TestPDUErrors(t *testing.T) {
	setVar(t, &telnetLimit, 50*time.Millisecond)
	setVar(t, &trippLiteLimit, 50*time.Millisecond)

	for _, tc := range []struct {
		name string
		pdu  *fakePDU
		new  func(host, port, user, pass string) (PDU, error)
		line string // the line for outlet 4
	}{
		{"servertech", serverTech(), NewServerTechPDU, "on 4"},
		{"tripplite", trippLite(), NewTrippLitePDU, "loadctl on -o 4 --force"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.pdu.closeAt = tc.line
			tc.pdu.start(t)
			on := func(p PDU) error { return p.On(map[string]string{"n1": "4"}) }
			if err := on(tc.pdu.connect(t, tc.new)); err == nil {
				t.Error("no error when the PDU did not answer")
			}

			// the PDU refuses the password
			c, err := tc.new(tc.pdu.host, tc.pdu.port, "admn", "wrong")
			if err != nil {
				t.Fatal(err)
			}
			if err := on(c); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("wrong password: %v, want %v", err, os.ErrDeadlineExceeded)
			}

			silent := serverTech()
			silent.silent = true
			silent.start(t)
			c = silent.connect(t, tc.new)
			if err := on(c); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Errorf("no login prompt: %v, want %v", err, os.ErrDeadlineExceeded)
			}

			// a telnet error in the login, and then the prompts for the next steps
			broken := &fakePDU{login: "\xff\x01" + tc.pdu.prompt + tc.pdu.prompt}
			broken.start(t)
			c = broken.connect(t, tc.new)
			if err := on(c); err == nil || !strings.Contains(err.Error(), "unknown command: 1") {
				t.Errorf("a telnet error in the login: %v, want unknown command: 1", err)
			}
		})
	}
}

// Bug: the status succeeded when the PDU did not answer the logout, and a failed login gave
// the error of the next step.
func TestServerTechStatusErrors(t *testing.T) {
	outlets := map[string]string{"n1": ".AA1"}

	p := serverTech()
	p.reply = map[string]string{"status": statusReply}
	p.closeAfter = "status"
	p.start(t)
	if err := p.connect(t, NewServerTechPDU).Status(outlets); err == nil {
		t.Error("no error when the PDU did not answer the logout")
	}

	setVar(t, &telnetLimit, 50*time.Millisecond)
	silent := serverTech()
	silent.silent = true
	silent.start(t)
	if err := silent.connect(t, NewServerTechPDU).Status(outlets); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("no login prompt: %v, want %v", err, os.ErrDeadlineExceeded)
	}
}

// Bug: one time limit covered the login and the status, so a slow PDU gave no status.
func TestServerTechSlowStatus(t *testing.T) {
	setVar(t, &telnetLimit, 800*time.Millisecond)

	p := serverTech()
	p.reply = map[string]string{"status": statusReply}
	p.delay = 450 * time.Millisecond
	p.start(t)
	if err := p.connect(t, NewServerTechPDU).Status(map[string]string{"n1": ".AA1"}); err != nil {
		t.Error(err)
	}
}

// The lines that each action sends, one for each outlet.
func TestPDUCommands(t *testing.T) {
	outlets := map[string]string{"n1": ".AA1", "n2": ".AA2"}
	for _, tc := range []struct {
		name string
		pdu  *fakePDU
		new  func(host, port, user, pass string) (PDU, error)
		do   func(PDU, map[string]string) error
		want []string
	}{
		{"servertech on", serverTech(), NewServerTechPDU, PDU.On, []string{"exit", "on .AA1", "on .AA2"}},
		{"servertech off", serverTech(), NewServerTechPDU, PDU.Off, []string{"exit", "off .AA1", "off .AA2"}},
		{"servertech cycle", serverTech(), NewServerTechPDU, PDU.Cycle, []string{"exit", "reboot .AA1", "reboot .AA2"}},
		{"tripplite on", trippLite(), NewTrippLitePDU, PDU.On, []string{"exit", "loadctl on -o .AA1 --force", "loadctl on -o .AA2 --force"}},
		{"tripplite off", trippLite(), NewTrippLitePDU, PDU.Off, []string{"exit", "loadctl off -o .AA1 --force", "loadctl off -o .AA2 --force"}},
		{"tripplite cycle", trippLite(), NewTrippLitePDU, PDU.Cycle, []string{"exit", "loadctl cycle -o .AA1 --force", "loadctl cycle -o .AA2 --force"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.pdu.start(t)
			if err := tc.do(tc.pdu.connect(t, tc.new), outlets); err != nil {
				t.Fatal(err)
			}
			tc.pdu.clientClosed(t)
			if got := tc.pdu.commands(); !slices.Equal(got, tc.want) {
				t.Errorf("the PDU got %q, want %q", got, tc.want)
			}
		})
	}
}
