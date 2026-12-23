// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func TestHostStatsPrintAllKeys(t *testing.T) {
	h := &HostStats{QEMU: "11.1.3"}

	seen := map[string]bool{}
	for _, k := range hostInfoKeys {
		if seen[k] {
			t.Errorf("duplicate host info key %q", k)
		}
		seen[k] = true

		if h.Print(k) == "???" {
			t.Errorf("Print(%q) is not handled", k)
		}
	}
}

func TestVersionCache(t *testing.T) {
	calls := 0
	c := &versionCache{probe: func() ([]int, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("kvm not found")
		}
		return []int{11, 1, 3}, nil
	}}

	if got := c.get(); got != "" {
		t.Errorf("first call = %q, want empty string", got)
	}

	if got := c.get(); got != "11.1.3" {
		t.Errorf("second call = %q, want %q", got, "11.1.3")
	}

	if got := c.get(); got != "11.1.3" {
		t.Errorf("third call = %q, want %q", got, "11.1.3")
	}

	if calls != 2 {
		t.Errorf("version probe ran %d times, want 2", calls)
	}
}

func TestVersionCacheSharesFailedProbe(t *testing.T) {
	const callers = 5

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	joined := make(chan struct{}, callers)

	c := &versionCache{
		probe: func() ([]int, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			return nil, errors.New("kvm -version timed out")
		},
		joined: func() { joined <- struct{}{} },
	}

	var wg sync.WaitGroup
	results := make(chan string, callers)
	get := func() {
		defer wg.Done()
		results <- c.get()
	}

	wg.Add(1)
	go get()
	<-started

	wg.Add(callers - 1)
	for i := 1; i < callers; i++ {
		go get()
	}

	timeout := time.After(10 * time.Second)
	for i := 1; i < callers; i++ {
		select {
		case <-joined:
		case <-timeout:
			close(release)
			t.Fatalf("%d of %d callers joined the running probe", i-1, callers-1)
		}
	}
	close(release)
	wg.Wait()
	close(results)

	for got := range results {
		if got != "" {
			t.Errorf("get() = %q, want empty string", got)
		}
	}

	if n := calls.Load(); n != 1 {
		t.Errorf("version probe ran %d times for overlapping calls, want 1", n)
	}

	c.get()
	if n := calls.Load(); n != 2 {
		t.Errorf("version probe ran %d times after a failure, want 2", n)
	}
}

func TestParseQemuVersion(t *testing.T) {
	tests := []struct {
		out  string
		want string
	}{
		{"QEMU emulator version 11.1.3\nCopyright (c) 2003-2025 Fabrice Bellard and the QEMU Project developers\n", "11.1.3"},
		{"QEMU emulator version 7.2.15 (Debian 1:7.2+dfsg-7+deb12u12)\n", "7.2.15"},
		{"QEMU emulator version 8.2.2 (Debian 1:8.2.2+ds-0ubuntu1.4)\n", "8.2.2"},
		{"QEMU emulator version 9.0.0-rc1\n", "9.0.0"},
	}

	for _, tt := range tests {
		v, err := parseQemuVersion(tt.out)
		if err != nil {
			t.Errorf("parseQemuVersion(%q) error: %v", tt.out, err)
			continue
		}

		if got := printVersion(v); got != tt.want {
			t.Errorf("parseQemuVersion(%q) = %q, want %q", tt.out, got, tt.want)
		}
	}
}

func TestParseQemuVersionError(t *testing.T) {
	for _, out := range []string{"", "kvm: not found", "QEMU emulator version unknown"} {
		if v, err := parseQemuVersion(out); err == nil {
			t.Errorf("parseQemuVersion(%q) = %v, want error", out, v)
		}
	}
}

func TestProcessWrapperContextTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := processWrapperContext(ctx, "sleep", "10"); err == nil {
		t.Error("processWrapperContext returned no error after the timeout")
	}

	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("processWrapperContext returned after %v, want the timeout", d)
	}
}

// vmTHostProc makes the statistics of the host come from files.
func vmTHostProc(t *testing.T, files map[string]string) {
	t.Helper()

	old := hostProc
	hostProc = t.TempDir()
	t.Cleanup(func() { hostProc = old })
	for name, s := range files {
		if err := os.WriteFile(filepath.Join(hostProc, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHostCommand(t *testing.T) {
	ns := vmcTNamespace(t)
	vmTHostProc(t, map[string]string{
		"loadavg": "0.31 0.28 0.24 1/309 21658\n",
		"uptime":  "3661.50 9287.55\n",
		"meminfo": "MemTotal: 8388608 kB\nMemFree: 1048576 kB\nMemAvailable: 1 kB\nBuffers: 1048576 kB\nCached: 2097152 kB\nSwapCached: 7 kB\n",
	})

	oldQemu := hostQemu
	hostQemu = &versionCache{probe: func() ([]int, error) { return []int{11, 1, 3}, nil }}
	t.Cleanup(func() { hostQemu = oldQemu })

	want := map[string]string{"qemu": "11.1.3", "name": hostname, "load": "0.31 0.28 0.24", "uptime": "1h1m1.5s", "memtotal": "8192", "memused": "4096"}
	all := runCmdOK(t, ns, "host")[0]
	// phenix and scripts read the columns by position
	header := []string{"cpus", "load", "memused", "memtotal", "rx", "tx", "vms", "vmlimit", "androidvms", "cpucommit", "memcommit", "netcommit", "uptime", "qemu"}
	if diff := cmp.Diff(header, all.Header); diff != "" {
		t.Errorf("columns (-want +got):\n%s", diff)
	}
	for i, k := range all.Header {
		if v, ok := want[k]; ok && all.Tabular[0][i] != v {
			t.Errorf("column %v = %q, want %q", k, all.Tabular[0][i], v)
		}
	}
	for k, v := range want {
		if got := runCmdOK(t, ns, "host "+k)[0]; got.Response != v || got.Tabular != nil {
			t.Errorf("host %v = %q and rows %q, want %q", k, got.Response, got.Tabular, v)
		}
	}
	if got := (&HostStats{}).Print("nosuch"); got != "???" {
		t.Errorf("unknown field = %q", got)
	}
}

func TestHostStatsErrors(t *testing.T) {
	load := func() error { _, err := hostLoad(); return err }
	mem := func() error { _, _, err := hostStatsMemory(); return err }
	uptime := func() error { _, err := hostUptime(); return err }

	for _, tc := range []struct {
		file, in, err string
		read          func() error
	}{
		{"loadavg", "0.31 0.28", "could not read loadavg", load},
		{"uptime", "1", "malformed uptime", uptime},
		{"uptime", "a b", "invalid duration", uptime},
		{"meminfo", "MemTotal: x kB", "cannot parse meminfo MemTotal", mem},
		{"meminfo", "MemFree: x kB", "cannot parse meminfo MemFree", mem},
		{"meminfo", "Buffers: x kB", "cannot parse meminfo Buffers", mem},
		{"meminfo", "Cached: x kB", "cannot parse meminfo Cached", mem},
	} {
		vmTHostProc(t, map[string]string{tc.file: tc.in})
		wantErr(t, tc.read(), tc.err)
		vmTHostProc(t, nil)
		wantErr(t, tc.read(), "no such file")
	}
}
