// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"

	"github.com/kr/pty"
	"golang.org/x/net/websocket"
)

var ptys = map[int]*os.File{}
var ptyMu sync.Mutex

// consoleAttachTimeout is how long a new console may wait for its websocket
// before the minimega process and pty are reaped.
var consoleAttachTimeout = 30 * time.Second

// ptyReapers holds the pending reap timer for each pty with no websocket yet.
// A pty that is only in ptys has its websocket, and gets no second one.
var ptyReapers = map[int]*time.Timer{}

func respondJSON(w http.ResponseWriter, data interface{}) {
	js, err := json.Marshal(data)

	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(js)
}

// indexHandler handles all unmatched URLs, redirects / to /vms
func indexHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		http.Redirect(w, r, vmsPath(r), 302)
		return
	}

	// don't mess with this if we are tied to a namespace
	if *f_namespace != "" {
		http.NotFound(w, r)
		return
	}

	// potentially prefixed with a namespace
	log.Debug("URL: %v", r.URL)

	// only have a possible namespace -- redirect
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	if !strings.Contains(path, "/") {
		http.Redirect(w, r, "/"+path+"/", 302)
		return
	}

	ns, rest, ok := splitNamespace(r.URL)
	if !ok {
		http.NotFound(w, r)
		return
	}

	// add namespace to query values
	v := r.URL.Query()
	if v.Get("namespace") != "" {
		// something strange is going on
		http.NotFound(w, r)
		return
	}
	v.Set("namespace", ns)

	// patch up query and hand back to the mux
	r.URL.RawQuery = v.Encode()
	r.URL.Path = rest
	r.URL.RawPath = ""

	log.Debug("new URL: %v", r.URL)

	mux.ServeHTTP(w, r)
}

// splitNamespace splits the path of u into <namespace>/<rest of URL>. It splits
// the escaped path so that an escaped "/" stays in the namespace.
func splitNamespace(u *url.URL) (ns, rest string, ok bool) {
	name, path, ok := strings.Cut(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	if !ok {
		return "", "", false
	}

	ns, err := url.PathUnescape(name)
	if err != nil {
		return "", "", false
	}
	rest, err = url.PathUnescape(path)
	return ns, "/" + rest, err == nil
}

// vmsPath returns the VMs page, keeping the request's namespace prefix, or the
// query form when the prefix would collide with another route (e.g. "files").
func vmsPath(r *http.Request) string {
	ns := r.URL.Query().Get("namespace")
	if ns == "" || *f_namespace != "" {
		return "/vms"
	}

	path := "/" + url.PathEscape(ns) + "/vms"
	if isRoute(path) {
		return "/vms?" + url.Values{"namespace": {ns}}.Encode()
	}
	return path
}

// isRoute reports whether a handler other than indexHandler serves path.
func isRoute(path string) bool {
	_, pattern := mux.Handler(&http.Request{Method: http.MethodGet, URL: &url.URL{Path: path}})
	return pattern != "/"
}

func renderTemplate(w http.ResponseWriter, r *http.Request, t string, d interface{}) {
	lp := filepath.Join(*f_root, "templates", "_layout.tmpl")
	fp := filepath.Join(*f_root, "templates", t)

	info, err := os.Stat(fp)
	if err != nil {
		// 404 if template doesn't exist
		http.NotFound(w, r)
		return
	}

	if info.IsDir() {
		// 404 if directory
		http.NotFound(w, r)
		return
	}

	tmpl, err := template.ParseFiles(lp, fp)
	if err != nil {
		log.Error("%v", err.Error())
		http.Error(w, http.StatusText(500), 500)
		return
	}

	// buffered: a template can fail partway through its output
	var page bytes.Buffer
	if err := tmpl.ExecuteTemplate(&page, "layout", d); err != nil {
		log.Error("%v", err.Error())
		http.Error(w, http.StatusText(500), 500)
		return
	}

	page.WriteTo(w)
}

// Templated HTML responses
func templateHandler(w http.ResponseWriter, r *http.Request) {
	renderTemplate(w, r, r.URL.Path+".tmpl", nil)
}

// filesHandler ignores subpaths and renders the files template
func filesHandler(w http.ResponseWriter, r *http.Request) {
	log.Debug("files handler: %v", r.URL.Path)

	base := "/files/"

	i := strings.Index(r.URL.Path, base)
	path := r.URL.Path[:i]
	subdir := r.URL.Path[i+len(base):]

	cmd := NewCommand(r)
	cmd.Command = "ns run file list " + quote(subdir)
	data, err := tabular(cmd)
	// the page's table shows any other error
	if errors.Is(err, errNoResponse) {
		log.Error("list %v: %v", subdir, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	log.Debug("path: `%v`, subdir: `%v`", path, subdir)

	// count how many distinct files
	files := map[string]bool{}

	for _, v := range data {
		files[v["name"]] = true
	}

	// handle special case -- requesting a single file
	if len(files) == 1 {
		f := data[0]

		if f["name"] == subdir && f["dir"] == "" {
			downloadFile(w, r, subdir)
			return
		}
	}

	renderTemplate(w, r, "files.tmpl", nil)
}

// downloadFile sends a file from minimega. A failure after the first part
// aborts the connection, or a client would take a partial file for the whole.
func downloadFile(w http.ResponseWriter, r *http.Request, name string) {
	cmd := NewCommand(r)
	cmd.Command = "file stream " + quote(name)

	started := false
	start := func() {
		if started {
			return
		}
		started = true

		disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(name)})
		w.Header().Set("Content-Disposition", disposition)
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	fail := func(status int, msg string) {
		log.Error("download %v: %v", name, msg)
		if started {
			panic(http.ErrAbortHandler)
		}
		http.Error(w, msg, status)
	}

	ch := run(cmd)
	defer drain(ch)

	done := false
	for resps := range ch {
		for _, resp := range resps.Resp {
			if resp.Error != "" {
				fail(http.StatusInternalServerError, resp.Error)
				return
			}

			d, ok := resp.Data.(string)
			if !ok {
				fail(http.StatusInternalServerError, fmt.Sprintf("unexpected data type: %T", resp.Data))
				return
			}

			// should be a base64 encoded string
			start()
			dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(d))
			if _, err := io.Copy(w, dec); err != nil {
				log.Warn("unable to stream file (user may have cancelled download): %v", err)
				panic(http.ErrAbortHandler)
			}
		}

		done = !resps.Status && !resps.More
	}

	if !done {
		fail(http.StatusBadGateway, errNoResponse.Error())
		return
	}

	// an empty file has no parts
	start()
}

// screenshotHandler handles the following URLs via vmHandler:
//
//	/vm/<name>/screenshot.png
func screenshotHandler(w http.ResponseWriter, r *http.Request, name string) {
	log.Debug("screenshotHandler handler: %v", r.URL.Path)

	size := r.URL.Query().Get("size")
	do_encode := r.URL.Query().Get("base64") != ""

	var sizeInt int
	if size != "" {
		sizeInt, _ = strconv.Atoi(size)
	}

	vmType, ok, err := vmTypeForName(r, name)
	if err != nil {
		log.Error("screenshot of %q: %v", name, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}

	var screenshot []byte

	switch vmType {
	case "android":
		data, err := androidScreenshotGRPC(r, name, sizeInt)
		if err != nil {
			log.Error("android screenshot: %v", err)
			if errors.Is(err, errNoResponse) {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			http.NotFound(w, r)
			return
		}
		screenshot = data

	case "container":
		http.NotFound(w, r)
		return

	default:
		cmd := NewCommand(r)
		cmd.Command = fmt.Sprintf("vm screenshot %v file /dev/null", quote(name))
		if sizeInt > 0 {
			cmd.Command += fmt.Sprintf(" %d", sizeInt)
		}

		ch := run(cmd)
		defer drain(ch)

		done := false
		for resps := range ch {
			done = !resps.Status && !resps.More

			for _, resp := range resps.Resp {
				if resp.Error != "" {
					if strings.HasPrefix(resp.Error, "vm not running:") {
						continue
					}
					log.Errorln(resp.Error)
					http.Error(w, "unknown error", http.StatusInternalServerError)
					return
				}

				if resp.Data == nil {
					log.Info("no data")
					http.NotFound(w, r)
					return
				}

				if screenshot == nil {
					screenshot, _ = base64.StdEncoding.DecodeString(resp.Data.(string))
				} else {
					log.Error("received more than one response for vm screenshot")
				}
			}
		}

		if !done {
			log.Error("screenshot of %q: %v", name, errNoResponse)
			http.Error(w, errNoResponse.Error(), http.StatusBadGateway)
			return
		}
	}

	if screenshot == nil {
		http.NotFound(w, r)
		return
	}

	if do_encode {
		base64string := "data:image/png;base64," + base64.StdEncoding.EncodeToString(screenshot)
		w.Write([]byte(base64string))
	} else {
		w.Write(screenshot)
	}
}

// connectHandler handles the following URLs via vmHandler:
//
//	/vm/<name>/connect/
//	/vm/<name>/connect/ws
func connectHandler(w http.ResponseWriter, r *http.Request, name string) {
	log.Debug("connect request: %v", r.URL.Path)

	// find info about the VM that we need to connect
	var vmType string
	var host string
	var port int

	cmd := NewCommand(r)
	cmd.Command = "vm info"
	cmd.Columns = []string{"name", "host", "type", "vnc_port", "console_port"}
	cmd.Filters = []string{"name=" + quote(name)}

	vms, err := runTabularFunc(cmd)
	if err != nil {
		log.Error("connect to %q: %v", name, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	for _, vm := range vms {
		// the filter is case-insensitive
		if vm["name"] != name {
			continue
		}

		host = vm["host"]
		vmType = vm["type"]

		switch vmType {
		case "kvm":
			port, _ = strconv.Atoi(vm["vnc_port"])
		case "container":
			port, _ = strconv.Atoi(vm["console_port"])
		case "android":
			// Android VMs do not require a VNC/terminal port for the
			// placeholder connect page. Android API routes are handled
			// under /vm/<name>/android/...
		default:
			log.Info("unknown VM type: %v", vmType)
			http.NotFound(w, r)
			return
		}
	}

	if vmType == "" || host == "" {
		http.NotFound(w, r)
		return
	}

	if vmType != "android" && port == 0 {
		http.NotFound(w, r)
		return
	}

	// check the request again to decide whether to serve the page or tunnel
	// the request
	if strings.HasSuffix(r.URL.Path, "/ws") {
		if vmType == "android" {
			http.NotFound(w, r)
			return
		}

		websocket.Handler(connectWsHandler(vmType, host, port)).ServeHTTP(w, r)
		return
	}

	// set no-cache headers
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate") // HTTP 1.1.
	w.Header().Set("Pragma", "no-cache")                                   // HTTP 1.0.
	w.Header().Set("Expires", "0")                                         // Proxies.

	switch vmType {
	case "kvm":
		http.ServeFile(w, r, filepath.Join(*f_root, "vnc.html"))
	case "container":
		http.ServeFile(w, r, filepath.Join(*f_root, "terminal.html"))
	case "android":
		http.ServeFile(w, r, filepath.Join(*f_root, "android.html"))
	}
}

// vmHandler handles the following URLs:
//
//	/vm/<name>/connect/
//	/vm/<name>/connect/ws
//	/vm/<name>/screenshot.png
//	POST /vm/<name>/start
//	POST /vm/<name>/stop
//	POST /vm/<name>/kill
func vmHandler(w http.ResponseWriter, r *http.Request) {
	log.Debug("vm request: %v", r.URL.Path)

	fields := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(fields) < 3 {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	name := fields[1]

	switch fields[2] {
	case "connect":
		if len(fields) == 3 || len(fields) == 4 {
			connectHandler(w, r, name)
			return
		}
	case "screenshot.png":
		if len(fields) == 3 {
			screenshotHandler(w, r, name)
			return
		}
	case "android":
		androidHandler(w, r, name, fields[3:])
		return
	case "start", "stop", "kill":
		if r.Method == http.MethodPost && len(fields) == 3 {
			cmd := NewCommand(r)
			cmd.Command = fmt.Sprintf("vm %v %v", fields[2], quote(name))

			var res string
			var errs []string
			all, err := runAll(cmd)
			for _, resps := range all {
				res += resps.Rendered
				if err := resps.Resp.Error(); err != "" {
					errs = append(errs, err)
				}
			}

			if len(errs) > 0 {
				http.Error(w, strings.Join(errs, "\n"), http.StatusBadRequest)
				return
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}

			w.Write([]byte(res))
			return
		}
	}

	http.NotFound(w, r)
	return
}

// noConfigsSaved is the error of "vm config restore" in a namespace with no
// saved configs, which is normal for a new namespace.
const noConfigsSaved = "no vm configs saved"

// vmsHandler handles the following URLs:
//
//	/vms/info.json
//	/vms/top.json
//	/vms/new
func vmsHandler(w http.ResponseWriter, r *http.Request) {
	log.Debug("vms request: %v", r.URL)

	fields := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(fields) != 2 {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	cmd := NewCommand(r)

	switch fields[1] {
	case "info.json":
		cmd.Command = "vm info"
		// don't care about quit or error state
		cmd.Filters = []string{
			"state!=quit",
			"state!=error",
		}
	case "top.json":
		cmd.Command = "vm top"
	case "new":
		switch r.Method {
		case http.MethodGet:
			// list the available VMs
			cmd.Command = "vm config restore"

			all, err := runAll(cmd)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}

			var names []string
			for _, resps := range all {
				resps.Resp = slices.DeleteFunc(resps.Resp, func(resp *minicli.Response) bool {
					return resp.Error == noConfigsSaved
				})

				for _, resp := range resps.Resp {
					for _, name := range strings.Split(resp.Response, "\n") {
						if name != "" {
							names = append(names, name)
						}
					}
				}
			}

			if err := responseError(all); err != nil && len(names) == 0 {
				log.Error("list saved configs: %v", err)
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}

			renderTemplate(w, r, "newvm.tmpl", names)
			return
		case http.MethodPost:
			// launch VM with specified name/config
			name := r.PostFormValue("name")
			kind := r.PostFormValue("kind")
			config := r.PostFormValue("config")

			cmd.Command = fmt.Sprintf("vm launch %v %v %v", quote(kind), quote(name), quote(config))

			// check for error
			all, err := runAll(cmd)
			for _, resps := range all {
				for _, resp := range resps.Resp {
					if resp.Error != "" {
						http.Error(w, resp.Error, http.StatusBadRequest)
						return
					}
				}
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}

			http.Redirect(w, r, vmsPath(r), http.StatusFound)
			return
		}

		http.Error(w, "not allowed", http.StatusMethodNotAllowed)
		return
	default:
		http.NotFound(w, r)
		return
	}

	vms, err := tabular(cmd)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	sortVMs(vms)
	respondJSON(w, vms)
}

// tabularHandler handles the following URLs:
//
//	/vlans.json
//	/hosts.json
//	/namespaces.json
func tabularHandler(w http.ResponseWriter, r *http.Request) {
	cmd := NewCommand(r)

	switch strings.Trim(r.URL.Path, "/") {
	case "vlans.json":
		cmd.Command = "vlans"
	case "hosts.json":
		cmd.Command = "host"
	case "namespaces.json":
		cmd.Command = "namespace"
	case "files.json":
		path := r.URL.Query().Get("path")
		cmd.Command = "ns run file list " + quote(path)
	default:
		http.NotFound(w, r)
		return
	}

	rows, err := tabular(cmd)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	respondJSON(w, rows)
}

// consoleHandler handles the following URLs:
//
//	/console
//	/console/<pid>/ws
//	/console/<pid>/size
//
// Must have -console=true to enable.
func consoleHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/console" {
		// create a new console
		cmd := exec.Command(*f_console, "-attach")

		tty, err := pty.Start(cmd)
		if err != nil {
			log.Error("start failed: %v", err)
			http.Error(w, "unable to start the console", http.StatusInternalServerError)
			return
		}

		pid := cmd.Process.Pid

		log.Info("spawned new minimega console, pid = %v", pid)

		ptyMu.Lock()
		ptys[pid] = tty
		ptyReapers[pid] = time.AfterFunc(consoleAttachTimeout, func() {
			ptyMu.Lock()
			defer ptyMu.Unlock()

			if _, ok := ptyReapers[pid]; !ok {
				return
			}

			log.Warn("console %v never attached, reaping", pid)
			delete(ptyReapers, pid)
			delete(ptys, pid)
			tty.Close()
			cmd.Process.Kill()
			cmd.Wait()
		})
		ptyMu.Unlock()

		data := struct{ Pid int }{
			Pid: pid,
		}
		renderTemplate(w, r, "console.tmpl", &data)
		return
	}

	path := strings.Split(r.URL.Path, "/")

	if len(path) != 4 {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	pid, err := strconv.Atoi(path[2])
	if err != nil {
		http.Error(w, "invalid pid", http.StatusBadRequest)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}

	ptyMu.Lock()
	tty, ok := ptys[pid]
	_, waiting := ptyReapers[pid]
	ptyMu.Unlock()
	if !ok {
		http.Error(w, "pty not found", http.StatusNotFound)
		return
	}

	switch path[3] {
	case "size":
		rows, err := strconv.ParseUint(r.FormValue("rows"), 10, 16)
		cols, err2 := strconv.ParseUint(r.FormValue("cols"), 10, 16)
		if err != nil || err2 != nil {
			http.Error(w, "invalid rows/cols", http.StatusBadRequest)
			return
		}

		log.Info("resize %v to %vx%v", pid, cols, rows)

		ws := struct {
			R, C, X, Y uint16
		}{
			R: uint16(rows), C: uint16(cols),
		}
		_, _, errno := syscall.Syscall(
			syscall.SYS_IOCTL,
			tty.Fd(),
			syscall.TIOCSWINSZ,
			uintptr(unsafe.Pointer(&ws)),
		)
		if errno != 0 {
			log.Error("unable to set winsize: %v", syscall.Errno(errno))
			http.Error(w, "set winsize failed", http.StatusInternalServerError)
			return
		}

		// make sure winsize gets processed, hopefully the user isn't typing...
		time.Sleep(100 * time.Millisecond)
		io.WriteString(tty, "\n")
		return
	case "ws":
		if !waiting {
			http.Error(w, "console is already attached", http.StatusConflict)
			return
		}

		// run this in a separate goroutine so that we unlock ptyMu
		websocket.Handler(consoleWsHandler(tty, pid)).ServeHTTP(w, r)

		return
	default:
		http.NotFound(w, r)
	}
}

// commandHandler handles the following URLs:
//
//	/command
//
// Example usage:
//
//	  curl 'http://localhost:9001/command' -d '{
//		"command": "vm info"
//	  }'
//
//	  curl 'http://localhost:9001/command' -d '{
//		"command": "vm info",
//		"columns": ["name", "hostname"],
//		"filters": ["state=building"]
//	  }'
//
// Must have -console=true to enable.
func commandHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "must use POST", http.StatusMethodNotAllowed)
		return
	}

	cmd := NewCommand(r)
	if err := json.NewDecoder(r.Body).Decode(cmd); err != nil {
		log.Error("unable to parse body: %v", err)
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	if cmd.blank() {
		http.Error(w, "must specify command", http.StatusBadRequest)
		return
	}
	cmd.UserText = true

	all, err := runAll(cmd)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	resps := []minicli.Responses{}
	for _, resp := range all {
		resps = append(resps, resp.Resp)
	}

	respondJSON(w, resps)
}

// androidHandler handles Android Emulator WebRTC API routes under:
//
//	/vm/<name>/android/...
func androidHandler(w http.ResponseWriter, r *http.Request, name string, fields []string) {
	log.Debug("android handler: %v", r.URL.Path)

	vmType, _, err := vmTypeForName(r, name)
	if err != nil {
		log.Error("android request for %q: %v", name, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if vmType != "android" {
		http.NotFound(w, r)
		return
	}

	if len(fields) < 1 {
		http.NotFound(w, r)
		return
	}

	// /vm/<name>/android/display/ws — screenshot streaming WebSocket
	if len(fields) == 2 && fields[0] == "display" && fields[1] == "ws" {
		host, grpcPort, err := resolveAndroidGRPC(r, name)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		websocket.Handler(androidDisplayWsHandler(host, grpcPort)).ServeHTTP(w, r)
		return
	}

	// /vm/<name>/android/api/v1/emulator/...
	if len(fields) != 4 || fields[0] != "api" || fields[1] != "v1" || fields[2] != "emulator" {
		http.NotFound(w, r)
		return
	}

	switch fields[3] {
	case "status":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		androidStatusGRPCHandler(w, r, name)
		return

	case "gps":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		androidGPSGRPCHandler(w, r, name)
		return

	case "rotation":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		androidRotationGRPCHandler(w, r, name)
		return

	default:
		http.NotFound(w, r)
		return
	}
}

// vmTypeForName returns the VM type for a given VM name, false if there is no
// such VM, and an error if the query fails.
func vmTypeForName(r *http.Request, name string) (string, bool, error) {
	cmd := NewCommand(r)
	cmd.Command = "vm info"
	cmd.Columns = []string{"name", "type"}
	cmd.Filters = []string{"name=" + quote(name)}

	vms, err := runTabularFunc(cmd)
	if err != nil {
		return "", false, err
	}

	for _, vm := range vms {
		// the filter is case-insensitive
		if vm["name"] == name {
			return vm["type"], true, nil
		}
	}

	return "", false, nil
}

// dispositionEscaper escapes the quoted file name in a Content-Disposition header.
var dispositionEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func minibuilderHandler(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(r.URL.Path, "/")
	lp := parts[len(parts)-1]

	switch lp {
	case "export", "open":
		http.Error(w, "miniweb cannot "+lp+" a drawing", http.StatusNotImplemented)
	case "save":
		// target filename
		fname := r.FormValue("filename")
		if fname == "" {
			fname = "export"
		}

		// target format
		format := r.FormValue("format")
		if format == "" {
			format = "xml"
		}

		log.Info("%s", fmt.Sprintf("Saving file %s as %s", fname, format))

		data, err := url.QueryUnescape(r.FormValue("xml"))
		if err != nil {
			log.Warn("Unable to decode XML")
			http.Error(w, "unable to decode the xml parameter: "+err.Error(), http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "text/plain")

		// the web UI escapes the name a second time
		name, err := url.PathUnescape(fname)
		if err != nil {
			name = fname
		}

		dis := fmt.Sprintf("attachment; filename=\"%s\"; filename*=UTF-8''%s", dispositionEscaper.Replace(fname), url.PathEscape(name))
		w.Header().Set("Content-Disposition", dis)
		w.WriteHeader(http.StatusOK)

		fmt.Fprint(w, data)

	default:
		http.NotFound(w, r)
	}
}

func commandsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "must use POST", http.StatusMethodNotAllowed)
		return
	}

	ns := NewCommand(r).Namespace

	cmds := []*Command{}
	if err := json.NewDecoder(r.Body).Decode(&cmds); err != nil {
		log.Error("unable to parse body: %v", err)
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}

	resps := []minicli.Responses{}
	for _, cmd := range cmds {
		if cmd == nil || cmd.blank() {
			log.Info("must specify command")
			continue
		}

		cmd.Namespace = ns
		cmd.UserText = true

		all, err := runAll(cmd)
		if err != nil {
			http.Error(w, fmt.Sprintf("%v: %v", cmd.Command, err), http.StatusBadGateway)
			return
		}

		for _, resp := range all {
			resps = append(resps, resp.Resp)
		}
	}

	respondJSON(w, resps)
}
