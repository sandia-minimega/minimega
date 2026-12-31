// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"text/tabwriter"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// The services add to these totals, and report prints them.
var (
	dnsReportHits     atomic.Uint64
	ftpReportHits     atomic.Uint64
	ftpTLSReportHits  atomic.Uint64
	httpReportHits    atomic.Uint64
	httpTLSReportHits atomic.Uint64
	sshReportBytes    atomic.Uint64
	smtpReportMail    atomic.Uint64
	ircReportHits     atomic.Uint64
)

// report prints the totals and rates of the enabled services every
// reportWait, until ctx is done.
func report(ctx context.Context, reportWait time.Duration) {
	rows := []struct {
		enabled bool
		name    string
		unit    string
		total   *atomic.Uint64
		last    uint64
	}{
		{enabled: *f_dns || *f_dnsv4 || *f_dnsv6, name: "dns", unit: "hits", total: &dnsReportHits},
		{enabled: *f_ftp, name: "ftp", unit: "hits", total: &ftpReportHits},
		{enabled: *f_ftps, name: "ftps", unit: "hits", total: &ftpTLSReportHits},
		{enabled: *f_http, name: "http", unit: "hits", total: &httpReportHits},
		{enabled: *f_https, name: "https", unit: "hits", total: &httpTLSReportHits},
		{enabled: *f_ssh, name: "ssh", unit: "bytes", total: &sshReportBytes},
		{enabled: *f_smtp, name: "smtp", unit: "mails", total: &smtpReportMail},
		{enabled: *f_irc, name: "irc", unit: "hits", total: &ircReportHits},
	}
	for i := range rows {
		rows[i].last = rows[i].total.Load()
	}

	lastTime := time.Now()

	for sleep(ctx, reportWait) {
		elapsedTime := time.Since(lastTime)
		lastTime = time.Now()

		log.Debugln("total elapsed time: ", elapsedTime)

		buf := new(bytes.Buffer)
		w := new(tabwriter.Writer)
		w.Init(buf, 0, 8, 0, '\t', 0)

		for i := range rows {
			r := &rows[i]
			total := r.total.Load()
			if r.enabled {
				fmt.Fprintf(w, "%v\t%v\t%.01f %v/min\n", r.name, total, float64(total-r.last)/elapsedTime.Minutes(), r.unit)
			}
			r.last = total
		}

		w.Flush()
		fmt.Println(buf.String())
	}
}
