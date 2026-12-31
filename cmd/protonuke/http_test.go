// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
)

// startPages starts an HTTP or HTTPS server for a client and returns a channel
// with the requests. The first page of the server has a link to the second one.
func startPages(t *testing.T, useTLS bool, handler http.HandlerFunc) <-chan *http.Request {
	t.Helper()

	return startPagesOn(t, useTLS, func(l net.Listener) net.Listener { return l }, handler)
}

// startPagesOn is startPages with a function that replaces the listener.
func startPagesOn(t *testing.T, useTLS bool, wrap func(net.Listener) net.Listener, handler http.HandlerFunc) <-chan *http.Request {
	t.Helper()

	requests := make(chan *http.Request, 10000)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r
		handler(w, r)
	}))
	s.Listener = wrap(s.Listener)
	if useTLS {
		s.TLS = &tls.Config{MinVersion: tls.VersionTLS10}
		s.StartTLS()
	} else {
		s.Start()
	}
	t.Cleanup(s.Close)
	targets(t, strings.TrimPrefix(strings.TrimPrefix(s.URL, "https://"), "http://"))
	set(t, &httpSiteCache, nil)
	set(t, &httpTLSSiteCache, nil)

	return requests
}

// waitRequest reads requests until one is for path.
func waitRequest(t *testing.T, requests <-chan *http.Request, path string) (r *http.Request) {
	t.Helper()

	polltest.UntilWithin(t, "the client requests "+path, polltestLong, func() bool {
		select {
		case r = <-requests:
			return r.URL.Path == path
		default:
			return false
		}
	})

	return r
}

// The client used a relative link as the name of a host.
func TestHTTPClientRelativeLink(t *testing.T) {
	for name, client := range map[string]service{"http": httpClient, "https": httpTLSClient} {
		t.Run(name, func(t *testing.T) {
			requests := startPages(t, name == "https", func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/":
					fmt.Fprint(w, `<a href="/dir/next">`)
				case "/dir/next":
					fmt.Fprint(w, `<a href='last#end'>`)
				}
			})
			start(t, client)
			waitRequest(t, requests, "/dir/next")
			waitRequest(t, requests, "/dir/last")
		})
	}
}

func TestPageLinks(t *testing.T) {
	body := `<a href="a.html"> <a href='/b?c=1#d'> <a href=//other/x> <a href="http://10.0.0.2/y">
		<a href="https://10.0.0.2/z"> <a href="mailto:a@b"> <a href="#top"> <a href="http://[::1"> <a href="?q">`

	for base, want := range map[string][]string{
		"http://10.0.0.1/dir/page": {
			"http://10.0.0.1/dir/a.html", "http://10.0.0.1/b?c=1", "http://other/x", "http://10.0.0.2/y",
			"http://10.0.0.1/dir/page", "http://10.0.0.1/dir/page?q",
		},
		"https://[::1]:8443": {
			"https://[::1]:8443/a.html", "https://[::1]:8443/b?c=1", "https://other/x", "https://10.0.0.2/z",
			"https://[::1]:8443", "https://[::1]:8443?q",
		},
	} {
		u, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(want, pageLinks(u.Scheme, u, body)); diff != "" {
			t.Errorf("links of %v (-want +got):\n%s", base, diff)
		}
	}
}

// The client requested <page>/<file> for a file of a page, and the wrong address
// for a file with the scheme of the other client.
func TestPageFiles(t *testing.T) {
	body := `<img src=a.png><img src='/b.js?c=1'><script src="../d.js"><img src=//other/x><img src="http://10.0.0.2/y">
		<img src="https://10.0.0.2/z"><img src="data:image/png;base64,AA=="><img src="ftp://10.0.0.2/f"><img src="http://%zz"><img src="http:///g">`

	for base, want := range map[string][]string{
		"http://10.0.0.1/dir/sub/page?q=1": {
			"http://10.0.0.1/dir/sub/a.png", "http://10.0.0.1/b.js?c=1", "http://10.0.0.1/dir/d.js", "http://other/x",
			"http://10.0.0.2/y", "https://10.0.0.2/z",
		},
		"https://[::1]:8443": {
			"https://[::1]:8443/a.png", "https://[::1]:8443/b.js?c=1", "https://[::1]:8443/d.js", "https://other/x",
			"http://10.0.0.2/y", "https://10.0.0.2/z",
		},
	} {
		u, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(want, pageFiles(u, body)); diff != "" {
			t.Errorf("files of %v (-want +got):\n%s", base, diff)
		}
	}
}

// The client requests the files of a page from the server that sent the page,
// also after a redirect.
func TestHTTPClientFiles(t *testing.T) {
	for _, tt := range []struct {
		scheme, other string
		request       func(context.Context, string, *http.Client) uint64
	}{
		{"http", "https", httpClientRequest},
		{"https", "http", httpTLSClientRequest},
	} {
		t.Run(tt.scheme, func(t *testing.T) {
			var first, second string
			others := startPages(t, tt.other == "https", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/dir/page" {
					fmt.Fprintf(w, `<img src=image.png><script src="/s.js"><img src="%v/first.png"><img src=ftp://127.0.0.1/x>`, first)
				}
			})
			second = tt.other + "://" + keys[0]
			requests := startPages(t, tt.scheme == "https", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/" {
					http.Redirect(w, r, second+"/dir/page", http.StatusFound)
				}
			})
			first = tt.scheme + "://" + keys[0]
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true}}

			tt.request(context.Background(), keys[0], client)
			for _, want := range []struct {
				requests <-chan *http.Request
				paths    []string
			}{{requests, []string{"/", "/first.png"}}, {others, []string{"/dir/page", "/dir/image.png", "/s.js"}}} {
				var got []string
				for len(want.requests) > 0 {
					got = append(got, (<-want.requests).URL.Path)
				}
				if diff := cmp.Diff(want.paths, got); diff != "" {
					t.Errorf("requests (-want +got):\n%s", diff)
				}
			}
		})
	}
}

// The HTTP client checked the certificate of an https address that a page led to.
func TestHTTPClientSelfSigned(t *testing.T) {
	secure := startPages(t, true, func(http.ResponseWriter, *http.Request) {})
	to := "https://" + keys[0] + "/page"
	startPages(t, false, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, to, http.StatusFound) })

	start(t, httpClient)
	waitRequest(t, secure, "/page")
}

// After a redirect from http to https, or the other way, the client put its own
// scheme before each link of the page, and did not follow a link with its scheme.
func TestHTTPClientRedirect(t *testing.T) {
	for _, tt := range []struct {
		scheme, other string
		request       func(context.Context, string, *http.Client) uint64
	}{
		{"http", "https", httpClientRequest},
		{"https", "http", httpTLSClientRequest},
	} {
		t.Run(tt.scheme, func(t *testing.T) {
			var first, second string
			others := startPages(t, tt.other == "https", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/page" {
					fmt.Fprintf(w, `<a href="/rel"><a href="%v/abs">`, first)
				}
			})
			second = tt.other + "://" + keys[0]
			requests := startPages(t, tt.scheme == "https", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/" {
					http.Redirect(w, r, second+"/page", http.StatusFound)
				}
			})
			first = tt.scheme + "://" + keys[0]
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true}}

			// the first request is for the only page that the client knows
			for _, want := range []struct {
				requests <-chan *http.Request
				path     string
			}{{others, "/page"}, {others, "/rel"}, {requests, "/abs"}} {
				polltest.UntilWithin(t, "the client requests "+want.path, polltestLong, func() bool {
					if tt.request(context.Background(), keys[0], client) == 0 {
						t.Fatal("a request fails")
					}
					for {
						select {
						case r := <-want.requests:
							if r.URL.Path == want.path {
								return true
							}
						default:
							return false
						}
					}
				})
			}
		})
	}
}

// At the stop, the client ends the request for a file of a page, and closes the
// connections that it keeps for the next request.
func TestHTTPClientStop(t *testing.T) {
	for name, client := range map[string]service{"http": httpClient, "https": httpTLSClient} {
		for _, page := range []string{"<img src=silent>", "no files"} {
			t.Run(name+"_"+page, func(t *testing.T) {
				var l *countedListener
				requests := startPagesOn(t, name == "https", func(tcp net.Listener) net.Listener {
					l = &countedListener{Listener: tcp}
					return l
				}, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/silent" {
						select {
						case <-r.Context().Done():
						case <-time.After(polltestLong):
						}
						return
					}
					fmt.Fprint(w, page)
				})
				if page == "no files" {
					// the stop is between two requests
					set(t, f_mean, 200*time.Millisecond)
					set(t, f_max, 200*time.Millisecond)
				}
				out := logOutput(t)
				stop := start(t, client)

				if page == "no files" {
					waitLog(t, out, "INFO http.go")
				} else {
					waitRequest(t, requests, "/silent")
				}
				stop()
				polltest.Until(t, "the client closes its connections", func() bool { return l.open.Load() == 0 })
			})
		}
	}
}

// Each link and each file of a page is a request that the client can make.
func FuzzPageLinks(f *testing.F) {
	f.Add(`<a href="a.html"><a href='http://b/c'><a href=mailto:d@e>`)
	f.Add(`href=http://%zz href="//" href='http://[' href=: href=http://:`)
	f.Add(`<img src=a.png><img src='https://b/c'><img src=data:,x><img src=//><img src=http://%zz>`)

	base := &url.URL{Scheme: "http", Host: "10.0.0.1", Path: "/dir/page"}
	f.Fuzz(func(t *testing.T, body string) {
		for _, link := range pageLinks("http", base, body) {
			r, err := http.NewRequest(http.MethodGet, link, nil)
			if err != nil || r.URL.Scheme != "http" || r.URL.Host == "" {
				t.Errorf("link %q: %v", link, err)
			}
		}
		for _, file := range pageFiles(base, body) {
			r, err := http.NewRequest(http.MethodGet, file, nil)
			if err != nil || r.URL.Scheme != "http" && r.URL.Scheme != "https" || r.URL.Host == "" {
				t.Errorf("file %q: %v", file, err)
			}
		}
	})
}

// A page that ended too early counted as a good one.
func TestHTTPClientShortPage(t *testing.T) {
	for name, client := range map[string]service{"http": httpClient, "https": httpTLSClient} {
		t.Run(name, func(t *testing.T) {
			startPages(t, name == "https", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "100")
				fmt.Fprint(w, "short")
			})
			out := logOutput(t)
			start(t, client)
			waitLog(t, out, "unexpected EOF")
		})
	}
}

// Bug: the info lines of the HTTPS client, and of all files, had the memory of the
// client in place of the host.
func TestHTTPClientLog(t *testing.T) {
	for name, request := range map[string]func(context.Context, string, *http.Client) uint64{
		"http": httpClientRequest, "https": httpTLSClientRequest,
	} {
		t.Run(name, func(t *testing.T) {
			startPages(t, name == "https", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "<img src=x>") })
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true}}
			out := logOutput(t)
			request(context.Background(), keys[0], client)

			url := name + "://" + keys[0]
			for _, want := range []string{url, url + "/x"} {
				if want = fmt.Sprintf(": %v %v %v ", name, keys[0], want); !strings.Contains(out.String(), want) {
					t.Errorf("the log does not have %q:\n%v", want, out)
				}
			}
		})
	}
}

// Bug: a request that failed counted as a hit.
func TestHTTPClientHits(t *testing.T) {
	for _, tt := range []struct {
		name   string
		client service
		total  *atomic.Uint64
	}{
		{"http", httpClient, &httpReportHits},
		{"https", httpTLSClient, &httpTLSReportHits},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var n atomic.Int32
			startPages(t, tt.name == "https", func(w http.ResponseWriter, r *http.Request) {
				if n.Add(1)%2 == 1 {
					w.Header().Set("Content-Length", "100")
				}
				fmt.Fprint(w, "page")
			})
			out := logOutput(t)
			before := tt.total.Load()
			stop := start(t, tt.client)
			polltest.UntilWithin(t, "the client sends 6 requests", polltestLong, func() bool { return n.Load() >= 6 })
			stop()

			pages := uint64(strings.Count(out.String(), "INFO http.go"))
			if got := tt.total.Load() - before; got != pages || pages == 0 {
				t.Errorf("%v hits for %v pages and %v requests", got, pages, n.Load())
			}
		})
	}
}

// serveHTTP gives a request to the handler of the servers.
func serveHTTP(r *http.Request) *httptest.ResponseRecorder {
	httpSetup()
	w := httptest.NewRecorder()
	httpMux.ServeHTTP(w, r)

	return w
}

func TestHTTPImageSize(t *testing.T) {
	if w := serveHTTP(httptest.NewRequest(http.MethodGet, "/image.png?size=x", nil)); w.Code != http.StatusBadRequest {
		t.Errorf("size x: status %v, want 400", w.Code)
	}

	for path, side := range map[string]int{"/image.png": 15, "/1/image.png?size=400B": 10, "/image.png?size=1KB": 16} {
		w := serveHTTP(httptest.NewRequest(http.MethodGet, path, nil))
		m, err := png.Decode(w.Body)
		if err != nil || m.Bounds().Dx() != side || m.Bounds().Dy() != side {
			t.Errorf("%v: status %v, error %v, want an image of %v x %v", path, w.Code, err, side, side)
		}
	}
}

// startHTTP starts a server of protonuke and returns its URL and a client for
// it.
func startHTTP(t *testing.T, name string) (string, *http.Client) {
	t.Helper()

	// the setup runs one time in a process
	reset := func() { httpReady, httpFS = false, nil }
	reset()
	t.Cleanup(reset)

	s := httpServer
	if name == "https" {
		s = httpTLSServer
	}
	port, _ := startServer(t, s)

	return name + "://127.0.0.1:" + port, &http.Client{Transport: &http.Transport{
		TLSClientConfig:    &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives:  true,
		DisableCompression: true,
	}}
}

// fetch returns the status, the header, and the body of a reply.
func fetch(t *testing.T, client *http.Client, method, url string) (int, http.Header, string) {
	t.Helper()

	r, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, resp.Header, string(body)
}

func TestHTTPServer(t *testing.T) {
	for name, total := range map[string]*atomic.Uint64{"http": &httpReportHits, "https": &httpTLSReportHits} {
		t.Run(name, func(t *testing.T) {
			url, client := startHTTP(t, name)
			before := total.Load()

			status, header, body := fetch(t, client, http.MethodGet, url+"/x")
			if status != http.StatusOK || !strings.HasPrefix(header.Get("Server"), "protonuke/") {
				t.Errorf("status %v, header %v", status, header)
			}
			links := regexp.MustCompile(`href="`+url+`/\d+"`).FindAllString(body, -1)
			if len(links) != 3 || !strings.Contains(body, "<img src=image.png>") || !regexp.MustCompile(`request URI: 127.0.0.1:\d+ /x<`).MatchString(body) {
				t.Errorf("page:\n%v", body)
			}
			if !strings.Contains(body, fmt.Sprintf("hits: %v<", hits.Load()-map[string]uint64{"http": 1}[name])) {
				t.Errorf("the page does not have the number of hits before it:\n%v", body)
			}

			if status, _, _ := fetch(t, client, http.MethodPost, url); status != http.StatusAccepted {
				t.Errorf("POST: status %v", status)
			}
			polltest.Until(t, "the server counts 2 hits", func() bool { return total.Load() == before+2 })
		})
	}
}

func TestHTTPServerRoot(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	set(t, f_httproot, dir)
	url, client := startHTTP(t, "http")

	if status, _, body := fetch(t, client, http.MethodGet, url+"/file"); status != http.StatusOK || body != "content" {
		t.Errorf("status %v, body %q", status, body)
	}
	if status, _, _ := fetch(t, client, http.MethodGet, url+"/none"); status != http.StatusNotFound {
		t.Errorf("a file that does not exist: status %v", status)
	}
}

func TestHTTPServerGzip(t *testing.T) {
	set(t, f_httpGzip, true)
	url, client := startHTTP(t, "http")

	_, header, body := fetch(t, client, http.MethodGet, url+"/image.png")
	if header.Get("Content-Encoding") != "gzip" || header.Get("Content-Type") != "image/png" {
		t.Errorf("header %v", header)
	}
	r, err := gzip.NewReader(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := png.Decode(r); err != nil {
		t.Error(err)
	}
}

// The client gets the files of a page, sends its cookies and its user agent,
// and uses the TLS version of the user.
func TestHTTPClient(t *testing.T) {
	set(t, f_httpCookies, true)
	set(t, f_httpUserAgent, "tester")

	for _, tt := range []struct {
		name, version string
		client        service
		want          uint16
	}{
		{"http", "", httpClient, 0},
		{"https", "", httpTLSClient, tls.VersionTLS13},
		{"https", "tls1.0", httpTLSClient, tls.VersionTLS10},
		{"https", "tls1.1", httpTLSClient, tls.VersionTLS11},
		{"https", "tls1.2", httpTLSClient, tls.VersionTLS12},
		{"https", "tls1.3", httpTLSClient, tls.VersionTLS13},
	} {
		t.Run(tt.name+tt.version, func(t *testing.T) {
			set(t, f_tlsVersion, tt.version)
			var url atomic.Value
			requests := startPages(t, tt.name == "https", func(w http.ResponseWriter, r *http.Request) {
				http.SetCookie(w, &http.Cookie{Name: "id", Value: "7", Path: "/"})
				switch r.URL.Path {
				case "/":
					fmt.Fprintf(w, `<img src=x><script src="%v/y"> <img src=short><img src='%v://127.0.0.1:1/'><img src='%[2]v://%%zz'>`, url.Load(), tt.name)
				case "/short":
					w.Header().Set("Content-Length", "100")
					fmt.Fprint(w, "short")
				}
			})
			url.Store(tt.name + "://" + keys[0])
			out := logOutput(t)
			start(t, tt.client)

			if r := waitRequest(t, requests, "/"); r.UserAgent() != "tester" {
				t.Errorf("user agent %q", r.UserAgent())
			} else if r.TLS != nil && r.TLS.Version != tt.want {
				t.Errorf("TLS version %x, want %x", r.TLS.Version, tt.want)
			}
			// Bug: the requests for the files of a page did not have the user agent.
			for _, file := range []string{"/x", "/y"} {
				if r := waitRequest(t, requests, file); r.UserAgent() != "tester" {
					t.Errorf("%v: user agent %q", file, r.UserAgent())
				}
			}
			if c, err := waitRequest(t, requests, "/").Cookie("id"); err != nil || c.Value != "7" {
				t.Errorf("cookie = %v, %v", c, err)
			}
			waitLog(t, out, "connect: connection refused", "unexpected EOF, only copied 5 bytes", "invalid URL escape")
		})
	}
}

// The client keeps only its last pages.
func TestHTTPClientCache(t *testing.T) {
	for _, tt := range []struct {
		scheme  string
		cache   *[]string
		request func(context.Context, string, *http.Client) uint64
	}{
		{"http", &httpSiteCache, httpClientRequest},
		{"https", &httpTLSSiteCache, httpTLSClientRequest},
	} {
		t.Run(tt.scheme, func(t *testing.T) {
			var page string
			for i := range MAX_CACHE + 1 {
				page += fmt.Sprintf(`<a href="/%v">`, i)
			}
			startPages(t, tt.scheme == "https", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, page) })
			client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true}}

			for range 2 {
				if tt.request(context.Background(), keys[0], client) == 0 {
					t.Error("the request takes no time")
				}
				if want := fmt.Sprintf("%v://%v/%v", tt.scheme, keys[0], MAX_CACHE); len(*tt.cache) != MAX_CACHE || (*tt.cache)[MAX_CACHE-1] != want {
					t.Errorf("%v pages, the last one %v, want %v pages and %v", len(*tt.cache), (*tt.cache)[len(*tt.cache)-1], MAX_CACHE, want)
				}
			}
		})
	}
}

// A host that is not a part of a URL gives an error and not a request.
func TestHTTPClientInvalidHost(t *testing.T) {
	for _, request := range []func(context.Context, string, *http.Client) uint64{httpClientRequest, httpTLSClientRequest} {
		set(t, &httpSiteCache, nil)
		set(t, &httpTLSSiteCache, nil)
		out := logOutput(t)
		if request(context.Background(), "a b", http.DefaultClient) != 0 || !strings.Contains(out.String(), "invalid character") {
			t.Errorf("log:\n%v", out)
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHTTPClientIPv6(t *testing.T) {
	for want, request := range map[string]func(context.Context, string, *http.Client) uint64{
		"http://[fd00::1]":  httpClientRequest,
		"https://[fd00::1]": httpTLSClientRequest,
	} {
		set(t, &httpSiteCache, nil)
		set(t, &httpTLSSiteCache, nil)
		var got string
		request(context.Background(), "fd00::1", &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			got = r.URL.String()
			return nil, errors.New("no network")
		})})
		if got != want {
			t.Errorf("the client requests %v, want %v", got, want)
		}
	}
}
