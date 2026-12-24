// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build linux

package minilog

import (
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAddSyslog(t *testing.T) {
	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "udp",
			run: func(t *testing.T) {
				t.Helper()

				pc, err := net.ListenPacket("udp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}

				t.Cleanup(func() { pc.Close() })

				if err := AddSyslog("udp", pc.LocalAddr().String(), "mltest", WARN); err != nil {
					t.Fatalf("AddSyslog = %v", err)
				}

				if lvl, err := GetLevel("syslog"); lvl != WARN || err != nil {
					t.Errorf("GetLevel(syslog) = %v, %v; want warn, nil", lvl, err)
				}

				Info("hidden")
				Warn("shown")

				if err := pc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}

				buf := make([]byte, 4096)

				n, _, err := pc.ReadFrom(buf)
				if err != nil {
					t.Fatalf("read the syslog packet: %v", err)
				}

				msg := string(buf[:n])
				if !strings.HasPrefix(msg, "<30>") {
					t.Errorf("packet %q does not start with <30>", msg)
				}

				for _, want := range []string{"mltest", "WARN minilog_linux_test.go:", "shown"} {
					if !strings.Contains(msg, want) {
						t.Errorf("packet %q does not contain %q", msg, want)
					}
				}

				if strings.Contains(msg, "\x1b[") {
					t.Errorf("packet %q has a color code, want none", msg)
				}
			},
		},
		{
			name: "unknown network",
			run: func(t *testing.T) {
				t.Helper()

				if err := AddSyslog("bogus", "127.0.0.1:1", "t", INFO); err == nil {
					t.Errorf("AddSyslog(bogus) = nil, want an error")
				}

				if slices.Contains(Loggers(), "syslog") {
					t.Errorf("logger syslog is registered after an error")
				}
			},
		},
		{
			name: "local",
			run: func(t *testing.T) {
				t.Helper()

				err := AddSyslog("local", "", "mltest", INFO)

				if added := slices.Contains(Loggers(), "syslog"); added != (err == nil) {
					t.Errorf("AddSyslog(local) = %v, but syslog registered = %v", err, added)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(func() {
				DelSyslog()
			})

			tt.run(t)
		})
	}
}

// closeFunc is an io.Closer that calls itself.
type closeFunc func()

func (f closeFunc) Close() error {
	f()

	return nil
}

// DelSyslog removes the logger before it closes the connection: a write in
// between would open the connection again.
func TestDelSyslogOrder(t *testing.T) {
	t.Cleanup(DelSyslog)

	var got []bool
	AddLogger("syslog", io.Discard, WARN, false)
	syslogConn = closeFunc(func() { got = append(got, slices.Contains(Loggers(), "syslog")) })
	DelSyslog()

	if !slices.Equal(got, []bool{false}) {
		t.Errorf("logger syslog is registered at each close = %v, want [false]", got)
	}
}

// Bug: a second AddSyslog and the removal of the logger left the connection open.
func TestSyslogClosesConnection(t *testing.T) {
	t.Cleanup(DelSyslog)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	var conns []net.Conn
	for range 2 {
		if err := AddSyslog("tcp", l.Addr().String(), "mltest", WARN); err != nil {
			t.Fatal(err)
		}
		c, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns = append(conns, c)
	}
	Warn("shown")
	DelSyslog()
	DelSyslog()
	Warn("hidden")

	for i, want := range []string{"", "shown"} {
		if err := conns[i].SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(conns[i])
		if err != nil {
			t.Errorf("connection %d is still open: %v", i, err)
		}
		if got := string(b); !strings.Contains(got, want) || strings.Contains(got, "hidden") || want == "" && got != "" {
			t.Errorf("connection %d got %q, want %q", i, got, want)
		}
	}
}
