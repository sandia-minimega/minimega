// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// set gives a flag or another global a value for the time of the test.
func set[T any](t *testing.T, p *T, v T) {
	t.Helper()

	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// startReport runs report with its output on the scanner that it returns.
func startReport(t *testing.T, wait time.Duration) *bufio.Scanner {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	set(t, &os.Stdout, w)

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		report(ctx, wait)
	}()
	t.Cleanup(func() {
		stop()
		// a closed pipe ends a Println that waits for its reader
		r.Close()
		<-done
		w.Close()
	})

	return bufio.NewScanner(r)
}

// The totals had a data race: one goroutine added to them while report read
// them. The number of hits of the web page had the same race.
func TestReportNoRace(t *testing.T) {
	set(t, f_http, true)
	httpSetup()

	out := startReport(t, time.Millisecond)
	before := httpReportHits.Load()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 20 {
			httpMux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		}
	}()
	for range 20 {
		httpMux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}
	for range 10 {
		out.Scan()
	}
	<-done

	if got := httpReportHits.Load() - before; got != 40 {
		t.Errorf("total after 40 requests = %v", got)
	}
}

func TestReportRows(t *testing.T) {
	for _, f := range []*bool{f_dns, f_ftp, f_ftps, f_http, f_https, f_ssh, f_smtp, f_irc} {
		set(t, f, true)
	}
	sshReportBytes.Store(7)

	out := startReport(t, time.Millisecond)

	// read tables until one has the new total and a rate
	var got []string
	for added := false; ; {
		got = nil
		for len(got) < 9 && out.Scan() {
			got = append(got, out.Text())
		}
		if !added {
			sshReportBytes.Add(100)
			added = true
			continue
		}
		if len(got) < 9 || !strings.HasSuffix(got[5], "\t0.0 bytes/min") {
			break
		}
	}

	// an empty line ends each table
	want := []string{
		`^dns\t+\d+\t+\d+\.\d hits/min$`,
		`^ftp\t+\d+\t+\d+\.\d hits/min$`,
		`^ftps\t+\d+\t+\d+\.\d hits/min$`,
		`^http\t+\d+\t+\d+\.\d hits/min$`,
		`^https\t+\d+\t+\d+\.\d hits/min$`,
		`^ssh\t+107\t+[1-9]\d+\.\d bytes/min$`,
		`^smtp\t+\d+\t+\d+\.\d mails/min$`,
		`^irc\t+\d+\t+\d+\.\d hits/min$`,
		`^$`,
	}
	for i, re := range want {
		if i >= len(got) || !regexp.MustCompile(re).MatchString(got[i]) {
			t.Fatalf("line %v does not match %v:\n%v", i, re, strings.Join(got, "\n"))
		}
	}

	// the next rate has only the bytes since this table
	for range want {
		out.Scan()
		if strings.HasPrefix(out.Text(), "ssh") && !strings.HasSuffix(out.Text(), "\t0.0 bytes/min") {
			t.Errorf("the next table has %q", out.Text())
		}
	}
}

// Bug: with -dnsv4 or -dnsv6 and no -dns, the report had no dns row.
func TestReportDNSFlags(t *testing.T) {
	for name, f := range map[string]*bool{"dns": f_dns, "dnsv4": f_dnsv4, "dnsv6": f_dnsv6} {
		t.Run(name, func(t *testing.T) {
			set(t, f, true)
			out := startReport(t, time.Millisecond)
			if out.Scan(); !strings.HasPrefix(out.Text(), "dns\t") {
				t.Errorf("the report starts with %q, want the dns row", out.Text())
			}
		})
	}
}
