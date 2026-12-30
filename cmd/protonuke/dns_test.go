package main

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// dnsClient must reach an IPv6 target: before the fix it dialed "::1:53".
func TestDNSClientIPv6Target(t *testing.T) {
	requireIPv6(t)
	targets(t, "::1")

	queried := make(chan struct{}, 1)
	pc, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(pc.LocalAddr().String())
	set(t, &dnsPort, port)

	srv := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		w.WriteMsg(m)
		select {
		case queried <- struct{}{}:
		default:
		}
	})}
	started := make(chan struct{})
	srv.NotifyStartedFunc = func() { close(started) }
	go srv.ActivateAndServe()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("DNS server on ::1 never started")
	}
	defer srv.Shutdown()

	start(t, dnsClient)

	select {
	case <-queried:
	case <-time.After(3 * time.Second):
		t.Fatal("dnsClient never got an answer from IPv6 target ::1")
	}
}

// queryDNS sends one question to the server on the loopback interface.
func queryDNS(t *testing.T, qtype uint16) *dns.Msg {
	t.Helper()

	m := new(dns.Msg)
	m.SetQuestion("vm.example.", qtype)
	r, err := dns.Exchange(m, net.JoinHostPort("127.0.0.1", dnsPort))
	if err != nil {
		t.Fatal(err)
	}
	if !r.Authoritative {
		t.Error("the reply is not authoritative")
	}

	return r
}

func TestDNSServer(t *testing.T) {
	for _, tt := range []struct {
		host   string
		random bool
		qtype  uint16
		rcode  int
		want   string // a regular expression for the data of the answer
	}{
		{"10.0.0.1", false, dns.TypeA, dns.RcodeSuccess, `10\.0\.0\.1`},
		{"fd00::1", false, dns.TypeAAAA, dns.RcodeSuccess, `fd00::1`},
		{"fd00::1", false, dns.TypeA, dns.RcodeNameError, ""},
		{"10.0.0.1", false, dns.TypeAAAA, dns.RcodeNameError, ""},
		{"", false, dns.TypeA, dns.RcodeNameError, ""},
		{"", true, dns.TypeA, dns.RcodeSuccess, `[0-9.]+`},
		{"", true, dns.TypeAAAA, dns.RcodeSuccess, `[0-9a-f:]+`},
		{"", false, dns.TypeCNAME, dns.RcodeSuccess, `cname\.vm\.example\.`},
		{"", false, dns.TypeMX, dns.RcodeSuccess, `0 mx\.vm\.example\.`},
		{"", false, dns.TypeSOA, dns.RcodeSuccess, `ns\.vm\.example\. admin-vm\.example\. 0 0 0 0 0`},
		{"", false, dns.TypeNS, dns.RcodeSuccess, ""},
	} {
		t.Run(fmt.Sprintf("%v_%v_%v", dns.TypeToString[tt.qtype], tt.host, tt.random), func(t *testing.T) {
			targets(t, strings.Fields(tt.host)...)
			set(t, f_randomhosts, tt.random)
			before := dnsReportHits.Load()
			port, _ := startServer(t, dnsServer)
			set(t, &dnsPort, port)

			r := queryDNS(t, tt.qtype)
			var got string
			for _, rr := range r.Answer {
				got += strings.TrimPrefix(rr.String(), rr.Header().String())
				if rr.Header().Ttl != ttl || rr.Header().Name != "vm.example." || rr.Header().Rrtype != tt.qtype {
					t.Errorf("header %v", rr.Header())
				}
			}
			if r.Rcode != tt.rcode || !regexp.MustCompile("^"+tt.want+"$").MatchString(got) {
				t.Errorf("status %v, answer %q", dns.RcodeToString[r.Rcode], got)
			}
			polltest.Until(t, "the server counts the query", func() bool { return dnsReportHits.Load() == before+1 })
		})
	}
}

// replyWriter keeps the reply of a handler.
type replyWriter struct {
	dns.ResponseWriter
	reply *dns.Msg
}

func (w *replyWriter) WriteMsg(m *dns.Msg) error {
	w.reply = m
	return nil
}

func TestHandleDNSRequestQuestions(t *testing.T) {
	for n, want := range map[int]int{0: dns.RcodeFormatError, 2: dns.RcodeNotImplemented} {
		w := new(replyWriter)
		handleDnsRequest(w, &dns.Msg{Question: make([]dns.Question, n)})
		if w.reply.Rcode != want {
			t.Errorf("%v questions: status %v, want %v", n, dns.RcodeToString[w.reply.Rcode], dns.RcodeToString[want])
		}
	}
}

// The client asks only for the types of its flags, and goes on after a query
// with no reply.
func TestDNSClientTypes(t *testing.T) {
	for _, tt := range []struct {
		v4, v6 bool
		want   []uint16
	}{
		{true, false, []uint16{dns.TypeA}},
		{false, true, []uint16{dns.TypeAAAA}},
		{false, false, questions},
	} {
		seen := make(chan uint16, 10000)
		port, _ := startServer(t, func(ctx context.Context, _ string) {
			conn, _ := listenPacket("udp", "")
			defer context.AfterFunc(ctx, func() { conn.Close() })()
			(&dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
				seen <- r.Question[0].Qtype
				if len(seen) == 1 {
					w.Write([]byte("invalid reply")) // the client gets an error
					return
				}
				w.WriteMsg(new(dns.Msg).SetReply(r))
			})}).ActivateAndServe()
		})
		set(t, &dnsPort, port)
		set(t, f_dnsv4, tt.v4)
		set(t, f_dnsv6, tt.v6)
		targets(t, "127.0.0.1")
		stop := start(t, dnsClient)

		types := make(map[uint16]bool)
		polltest.UntilWithin(t, "the client asks for each type", polltestLong, func() bool {
			if len(seen) > 1 {
				types[<-seen] = true
			}
			return len(types) == len(tt.want)
		})
		stop()
		for _, qtype := range tt.want {
			if !types[qtype] {
				t.Errorf("-dnsv4=%v -dnsv6=%v: no query of type %v", tt.v4, tt.v6, dns.TypeToString[qtype])
			}
		}
	}
}

// Bug: each built-in name ended with a slash, so the client asked for names such
// as "facebook.com/.", which no DNS server has.
func TestDomainNames(t *testing.T) {
	for _, name := range domains {
		if !isValidDNS(name) {
			t.Errorf("%q is not the name of a host", name)
		}
	}
}

func TestRandomAddrs(t *testing.T) {
	for range 1000 {
		if ip := randomIPv4Addr(); !isIPv4(ip) {
			t.Fatalf("randomIPv4Addr() = %v", ip)
		}
		if ip := randomIPv6Addr(); net.ParseIP(ip) == nil || !strings.Contains(ip, ":") {
			t.Fatalf("randomIPv6Addr() = %v", ip)
		}
	}
}
