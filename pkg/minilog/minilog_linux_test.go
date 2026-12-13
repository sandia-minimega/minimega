// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

//go:build linux

package minilog

import (
	golog "log"
	"log/syslog"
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
				if l, ok := loggers["syslog"]; ok {
					if err := l.logger.(*golog.Logger).Writer().(*syslog.Writer).Close(); err != nil {
						t.Error(err)
					}
				}

				DelLogger("syslog")
			})

			tt.run(t)
		})
	}
}
