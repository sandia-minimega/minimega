// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"fmt"
	"html/template"
	"image"
	"image/png"
	"io"
	"io/ioutil"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/version"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	MAX_CACHE = 128
)

var (
	htmlTemplate     *template.Template
	hits             atomic.Uint64
	httpSiteCache    []string
	httpTLSSiteCache []string
	httpReady        bool
	httpLock         sync.Mutex
	httpFS           http.Handler
	httpMux          *http.ServeMux

	httpImageMu sync.RWMutex // guards below
	httpImages  map[FileSize][]byte
)

type HtmlContent struct {
	URLs   []string
	Hits   uint64
	URI    string
	Secure bool
	Host   string
}

func httpClient(ctx context.Context, protocol string) {
	log.Debugln("httpClient")

	t := NewEventTicker(*f_mean, *f_stddev, *f_min, *f_max)

	idle := idleTimeout
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dial(ctx, protocol, addr, idle)
		},
		// a page can lead to an https URL
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}

	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
	}

	if *f_httpCookies {
		// TODO: see note about PublicSuffixList in cookiejar.Options
		client.Jar, _ = cookiejar.New(nil)
	}

	for t.Tick(ctx) {
		h, o := randomHost()
		log.Debug("http host %v from %v", h, o)
		httpClientRequest(ctx, h, client)
		httpReportHits.Add(1)
	}
}

func httpTLSClient(ctx context.Context, protocol string) {
	log.Debugln("httpTLSClient")

	t := NewEventTicker(*f_mean, *f_stddev, *f_min, *f_max)

	idle := idleTimeout
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		Proxy:           http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return dial(ctx, protocol, addr, idle)
		},
		TLSHandshakeTimeout: 10 * time.Second,
	}

	if *f_tlsVersion != "" {
		var version uint16
		switch *f_tlsVersion {
		case "tls1.0":
			version = tls.VersionTLS10
		case "tls1.1":
			version = tls.VersionTLS11
		case "tls1.2":
			version = tls.VersionTLS12
		}
		transport.TLSClientConfig.MinVersion = tls.VersionSSL30
		transport.TLSClientConfig.MaxVersion = version
	}

	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
	}

	if *f_httpCookies {
		// TODO: see note about PublicSuffixList in cookiejar.Options
		client.Jar, _ = cookiejar.New(nil)
	}

	for t.Tick(ctx) {
		h, o := randomHost()
		log.Debug("https host %v from %v", h, o)
		httpTLSClientRequest(ctx, h, client)
		httpTLSReportHits.Add(1)
	}
}

func httpClientRequest(ctx context.Context, h string, client *http.Client) (elapsed uint64) {
	httpSiteCache = append(httpSiteCache, h)
	if len(httpSiteCache) > MAX_CACHE {
		httpSiteCache = httpSiteCache[len(httpSiteCache)-MAX_CACHE:]
	}

	s := rand.NewSource(time.Now().UnixNano())
	r := rand.New(s)
	url := httpSiteCache[r.Int31()%int32(len(httpSiteCache))]

	log.Debugln("http using url: ", url)

	// url notation requires leading and trailing [] on ipv6 addresses
	if isIPv6(url) {
		url = "[" + url + "]"
	}

	// a link has a scheme, which a redirect can change
	if !strings.Contains(url, "://") {
		url = "http://" + url
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		log.Errorln(err)
		return
	}

	if *f_httpUserAgent != "" {
		req.Header.Set("User-Agent", *f_httpUserAgent)
	}

	start := time.Now().UnixNano()

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			log.Errorln(err)
		}
		return
	}

	defer resp.Body.Close()
	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		if ctx.Err() == nil {
			log.Errorln(err)
		}
		return
	}

	stop := time.Now().UnixNano()
	elapsed = uint64(stop - start)
	log.Info("http %v %v %vns", h, url, elapsed)

	// make sure to grab any images, javascript, css
	for _, v := range pageFiles(resp.Request.URL, string(body)) {
		log.Debugln("grabbing extra file: ", v)
		httpGet(ctx, v, false, client)
	}

	links := pageLinks("http", resp.Request.URL, string(body))
	if len(links) > 0 {
		httpSiteCache = append(httpSiteCache, links...)
		if len(httpSiteCache) > MAX_CACHE {
			httpSiteCache = httpSiteCache[len(httpSiteCache)-MAX_CACHE:]
		}
	}

	return
}

func httpTLSClientRequest(ctx context.Context, h string, client *http.Client) (elapsed uint64) {
	httpTLSSiteCache = append(httpTLSSiteCache, h)
	if len(httpTLSSiteCache) > MAX_CACHE {
		httpTLSSiteCache = httpTLSSiteCache[len(httpTLSSiteCache)-MAX_CACHE:]
	}

	s := rand.NewSource(time.Now().UnixNano())
	r := rand.New(s)
	url := httpTLSSiteCache[r.Int31()%int32(len(httpTLSSiteCache))]

	log.Debugln("https using url: ", url)

	// url notation requires leading and trailing [] on ipv6 addresses
	if isIPv6(url) {
		url = "[" + url + "]"
	}

	// a link has a scheme, which a redirect can change
	if !strings.Contains(url, "://") {
		url = "https://" + url
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		log.Errorln(err)
		return
	}

	if *f_httpUserAgent != "" {
		req.Header.Set("User-Agent", *f_httpUserAgent)
	}

	start := time.Now().UnixNano()
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			log.Errorln(err)
		}
		return
	}

	defer resp.Body.Close()
	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		if ctx.Err() == nil {
			log.Errorln(err)
		}
		return
	}

	stop := time.Now().UnixNano()
	elapsed = uint64(stop - start)
	log.Info("https %v %v %vns", client, url, elapsed)

	// make sure to grab any images, javascript, css
	for _, v := range pageFiles(resp.Request.URL, string(body)) {
		log.Debugln("grabbing extra file: ", v)
		httpGet(ctx, v, true, client)
	}

	links := pageLinks("https", resp.Request.URL, string(body))
	if len(links) > 0 {
		httpTLSSiteCache = append(httpTLSSiteCache, links...)
		if len(httpTLSSiteCache) > MAX_CACHE {
			httpTLSSiteCache = httpTLSSiteCache[len(httpTLSSiteCache)-MAX_CACHE:]
		}
	}

	return
}

func httpGet(ctx context.Context, file string, useTLS bool, client *http.Client) {
	if useTLS {
		start := time.Now().UnixNano()
		resp, err := httpDo(ctx, file, client)
		if err != nil {
			if ctx.Err() == nil {
				log.Errorln(err)
			}
		} else {
			n, err := io.Copy(ioutil.Discard, resp.Body)
			if err != nil && ctx.Err() == nil {
				log.Error("httpGet: %v, only copied %v bytes", err, n)
			}
			resp.Body.Close()
			stop := time.Now().UnixNano()
			log.Info("https %v %v %vns", client, file, stop-start)
		}
	} else {
		start := time.Now().UnixNano()
		resp, err := httpDo(ctx, file, client)
		if err != nil {
			if ctx.Err() == nil {
				log.Errorln(err)
			}
		} else {
			n, err := io.Copy(ioutil.Discard, resp.Body)
			if err != nil && ctx.Err() == nil {
				log.Error("httpGet: %v, only copied %v bytes", err, n)
			}
			resp.Body.Close()
			stop := time.Now().UnixNano()
			log.Info("http %v %v %vns", client, file, stop-start)
		}
	}
}

// httpDo is client.Get with a context.
func httpDo(ctx context.Context, url string, client *http.Client) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	return client.Do(req)
}

func parseBody(body string) []string {
	var ret []string
	img := `src=[\'"]?([^\'" >]+)`

	images := regexp.MustCompile(img)
	i := images.FindAllStringSubmatch(body, -1)
	for _, v := range i {
		ret = append(ret, v[1])
	}

	log.Debugln("got extra files: ", ret)
	return ret
}

// pageFiles returns the URLs of the files in the page at base.
func pageFiles(base *url.URL, body string) []string {
	var ret []string
	for _, file := range parseBody(body) {
		u, err := base.Parse(file)
		if err != nil {
			log.Errorln(err)
			continue
		}
		if u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" {
			log.Debugln("skipping file: ", file)
			continue
		}
		ret = append(ret, u.String())
	}

	return ret
}

func parseLinks(body string) []string {
	var ret []string
	lnk := `href=[\'"]?([^\'" >]+)`

	links := regexp.MustCompile(lnk)
	i := links.FindAllStringSubmatch(body, -1)
	for _, v := range i {
		ret = append(ret, v[1])
	}

	log.Debugln("got links: ", ret)
	return ret
}

// pageLinks returns the links in the page at base with the scheme of the
// client or of base, which differ after a redirect.
func pageLinks(scheme string, base *url.URL, body string) []string {
	var ret []string
	for _, link := range parseLinks(body) {
		u, err := base.Parse(link)
		if err != nil || u.Scheme != scheme && u.Scheme != base.Scheme || u.Hostname() == "" {
			log.Debugln("skipping link: ", link)
			continue
		}
		u.Fragment = ""
		ret = append(ret, u.String())
	}

	return ret
}

func httpSetup() {
	httpLock.Lock()
	defer httpLock.Unlock()

	if httpReady {
		return
	}
	httpReady = true

	if *f_httproot != "" {
		httpFS = http.FileServer(http.Dir(*f_httproot))
	}

	httpMux = http.NewServeMux()
	httpMux.HandleFunc("/", httpHandler)

	httpImages = make(map[FileSize][]byte)
	httpMakeImage(f_httpImageSize)

	var err error
	htmlTemplate, err = template.New("output").Parse(htmlsrc)
	if err != nil {
		log.Fatalln(err)
	}
}

func httpServer(ctx context.Context, p string) {
	log.Debugln("httpServer")
	httpSetup()
	server := &http.Server{
		Addr:    ":http",
		Handler: httpMux,
	}
	server.SetKeepAlivesEnabled(false)

	conn, err := listen(p, ":http")
	if err != nil {
		log.Fatalln(err)
	}

	defer context.AfterFunc(ctx, func() { server.Close() })()
	if err := server.Serve(conn); ctx.Err() == nil {
		log.Fatalln(err)
	}
}

func httpTLSServer(ctx context.Context, p string) {
	log.Debugln("httpTLSServer")
	httpSetup()
	cert, key := generateCerts()

	//log.Fatalln(http.ListenAndServeTLS(":https", cert, key, nil))
	server := &http.Server{
		Addr:    ":https",
		Handler: httpMux,
	}
	server.SetKeepAlivesEnabled(false)

	config := &tls.Config{}
	if config.NextProtos == nil {
		config.NextProtos = []string{"http/1.1"}
	}
	config.MinVersion = tls.VersionTLS10
	config.MaxVersion = tls.VersionTLS12

	var err error
	config.Certificates = make([]tls.Certificate, 1)
	config.Certificates[0], err = tls.LoadX509KeyPair(cert, key)
	if err != nil {
		log.Fatalln(err)
	}

	conn, err := listen(p, ":https")
	if err != nil {
		log.Fatalln(err)
	}

	tlsListener := tls.NewListener(conn, config)
	defer context.AfterFunc(ctx, func() { server.Close() })()
	if err := server.Serve(tlsListener); ctx.Err() == nil {
		log.Fatalln(err)
	}
}

func httpMakeImage(size FileSize) {
	pixelcount := size / 4
	side := int(math.Sqrt(float64(pixelcount)))
	log.Debug("Image served will be %v by %v", side, side)

	m := image.NewRGBA(image.Rect(0, 0, side, side))
	for i := 0; i < len(m.Pix); i++ {
		m.Pix[i] = uint8(rand.Int())
	}

	buf := new(bytes.Buffer)

	if *f_httpGzip {
		w := gzip.NewWriter(buf)
		png.Encode(w, m)
		w.Close()
	} else {
		png.Encode(buf, m)
	}

	httpImageMu.Lock()
	defer httpImageMu.Unlock()

	httpImages[size] = buf.Bytes()
}

func httpImageHandler(w http.ResponseWriter, r *http.Request) {
	size := f_httpImageSize

	v := r.URL.Query()
	if v.Get("size") != "" {
		size2, err := ParseFileSize(v.Get("size"))
		if err != nil {
			http.Error(w, "invalid size", http.StatusBadRequest)
			return
		}
		size = size2
	}

	var buf []byte
	var ok bool

	httpImageMu.RLock()
	buf, ok = httpImages[size]
	httpImageMu.RUnlock()

	if !ok {
		httpMakeImage(size)
	}

	httpImageMu.RLock()
	buf, _ = httpImages[size]
	httpImageMu.RUnlock()

	if *f_httpGzip {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Type", "image/png")
	}
	w.Write(buf)
}

func httpHandler(w http.ResponseWriter, r *http.Request) {
	log.Debug("request: %v %v", r.RemoteAddr, r.URL.String())
	var usingTLS bool
	if r.TLS != nil {
		log.Debugln("request using tls")
		usingTLS = true
	}

	w.Header().Set("Server", "protonuke/"+version.Revision)

	start := time.Now().UnixNano()
	if httpFS != nil {
		httpFS.ServeHTTP(w, r)
	} else if r.Method == http.MethodPost {
		w.WriteHeader(http.StatusAccepted)
	} else if strings.HasSuffix(r.URL.Path, "image.png") {
		httpImageHandler(w, r)
	} else {
		h := &HtmlContent{
			URLs:   randomURLs(),
			Hits:   hits.Load(),
			URI:    fmt.Sprintf("%v %v", r.RemoteAddr, r.URL.String()),
			Host:   r.Host,
			Secure: usingTLS,
		}
		err := htmlTemplate.Execute(w, h)
		if err != nil {
			log.Errorln(err)
		}
	}

	stop := time.Now().UnixNano()
	elapsed := uint64(stop - start)

	if usingTLS {
		log.Info("https %v %v %vns", r.RemoteAddr, r.URL, elapsed)
		httpTLSReportHits.Add(1)
	} else {
		log.Info("http %v %v %vns", r.RemoteAddr, r.URL, elapsed)
		hits.Add(1)
		httpReportHits.Add(1)
	}
}

func randomURLs() []string {
	var ret []string
	s := rand.NewSource(time.Now().UnixNano())
	r := rand.New(s)
	for i := 0; i < 3; i++ {
		url := r.Int31()
		ret = append(ret, fmt.Sprintf("%v", url))

	}
	log.Debugln("random urls: ", ret)
	return ret
}

var htmlsrc = `
<h1>protonuke</h1>

<p>request URI: {{.URI}}</p>

<p>
{{range $v := .URLs}}
<a href="http{{if $.Secure}}s{{end}}://{{$.Host}}/{{$v}}">{{$v}}</a><br>
{{end}}
</p>

<p>
hits: {{.Hits}}<br>
</p>

<p>
<img src=image.png>
</p>
`
