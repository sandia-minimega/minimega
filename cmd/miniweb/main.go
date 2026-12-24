// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/ioutil"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	defaultAddr = ":9001"
	defaultRoot = "web"
	defaultBase = "/tmp/minimega"
)

const banner = `miniweb, Copyright (2017) Sandia Corporation.
Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
the U.S. Government retains certain rights in this software.`

var (
	f_addr      = flag.String("addr", defaultAddr, "listen address")
	f_root      = flag.String("root", defaultRoot, "base path for web files")
	f_base      = flag.String("base", defaultBase, "base path for minimega")
	f_passwords = flag.String("passwords", "", "password file for auth")
	f_bootstrap = flag.Bool("bootstrap", false, "create password file for auth")
	f_console   = flag.String("console", "", "path to minimega to enable console (e.g. bin/minimega)")
	f_key       = flag.String("key", "", "key file for TLS in PEM format")
	f_cert      = flag.String("cert", "", "cert file for TLS in PEM format")
	f_namespace = flag.String("namespace", "", "limit miniweb to a namespace")
)

func usage() {
	fmt.Println(banner)
	fmt.Println("usage: miniweb [option]...")
	flag.PrintDefaults()
}

var mux = http.NewServeMux()

// shutdownTimeout bounds how long miniweb waits for open requests after
// SIGTERM. It is a variable only so that a test can shorten it.
var shutdownTimeout = 5 * time.Second

// readHeaderTimeout bounds how long a client can take to send the headers of a
// request.
var readHeaderTimeout = 30 * time.Second

// idleTimeout bounds how long a connection stays open between two requests.
var idleTimeout = 2 * time.Minute

// runServer runs listen until it returns or SIGTERM arrives, and returns the
// error of listen. On SIGTERM, it shuts server down: it waits up to
// shutdownTimeout for open requests, then closes the connections that remain.
// It then returns nil, so that main returns, unless the shutdown or listen
// failed. A coverage build does not write its counters when a signal ends the
// process.
func runServer(server *http.Server, listen func() error) error {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)
	defer signal.Stop(stop)

	errs := make(chan error, 1)
	go func() { errs <- listen() }()

	select {
	case err := <-errs:
		return err
	case <-stop:
	}

	log.Info("caught SIGTERM, shutting down")

	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	if err := server.Shutdown(ctx); errors.Is(err, context.DeadlineExceeded) {
		log.Warn("connections still open after %v, closing them", shutdownTimeout)
		server.Close()
	} else if err != nil {
		return err
	}

	if err := <-errs; !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}

func main() {
	flag.Usage = usage
	flag.Parse()

	log.Init()

	if *f_bootstrap {
		if *f_passwords == "" {
			log.Fatalln("must specify -password for bootstrap")
		}

		if err := bootstrap(*f_passwords); err != nil {
			log.Fatalln(err)
		}

		return
	}

	if *f_passwords != "" {
		if err := parsePasswords(*f_passwords); err != nil {
			log.Fatalln(err)
		}
	}

	if err := registerRoutes(); err != nil {
		log.Fatalln(err)
	}

	server := newServer()

	listen := server.ListenAndServe
	if *f_cert != "" && *f_key != "" {
		log.Info("serving HTTPS on %v", *f_addr)
		listen = func() error { return server.ListenAndServeTLS(*f_cert, *f_key) }
	} else if *f_cert != "" || *f_key != "" {
		log.Fatalln("must specify both cert and key files to enable TLS")
	} else {
		log.Info("serving HTTP on %v", *f_addr)
	}

	if err := runServer(server, listen); err != nil {
		log.Fatalln(err)
	}
}

// newServer returns the server for the routes in mux.
func newServer() *http.Server {
	return &http.Server{
		Addr:    *f_addr,
		Handler: mux,

		// a client that sends nothing must not hold a connection forever
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
	}
}

// registerRoutes adds the web files in -root and the handlers to mux.
func registerRoutes() error {
	files, err := ioutil.ReadDir(*f_root)
	if err != nil {
		return err
	}

	for _, f := range files {
		if f.IsDir() {
			path := fmt.Sprintf("/%s/", f.Name())
			dir := http.Dir(filepath.Join(*f_root, f.Name()))
			mux.Handle(path, http.StripPrefix(path, http.FileServer(dir)))
		}
	}

	mux.HandleFunc("/", mustAuth(indexHandler))

	mux.HandleFunc("/vms", mustAuth(templateHandler))
	mux.HandleFunc("/hosts", mustAuth(templateHandler))
	mux.HandleFunc("/vlans", mustAuth(templateHandler))
	mux.HandleFunc("/graph", mustAuth(templateHandler))
	mux.HandleFunc("/tilevnc", mustAuth(templateHandler))
	mux.HandleFunc("/minibuilder", mustAuth(templateHandler))

	mux.HandleFunc("/hosts.json", mustAuth(tabularHandler))
	mux.HandleFunc("/vlans.json", mustAuth(tabularHandler))
	mux.HandleFunc("/vms/info.json", mustAuth(vmsHandler))
	mux.HandleFunc("/vms/top.json", mustAuth(vmsHandler))
	mux.HandleFunc("/vms/new", mustAuth(vmsHandler))

	mux.HandleFunc("/files/", mustAuth(filesHandler))
	mux.HandleFunc("/files.json", mustAuth(tabularHandler))

	mux.HandleFunc("/minibuilder/", mustAuth(minibuilderHandler))

	mux.HandleFunc("/vm/", mustAuth(vmHandler))

	if *f_namespace == "" {
		mux.HandleFunc("/namespaces", mustAuth(templateHandler))
		mux.HandleFunc("/namespaces.json", mustAuth(tabularHandler))
	} else {
		mux.HandleFunc("/namespaces", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "namespaces disabled, see -namespace flag", http.StatusNotImplemented)
			return
		})
	}

	if *f_console != "" {
		mux.HandleFunc("/console", mustAuth(consoleHandler))
		mux.HandleFunc("/console/", mustAuth(consoleHandler))
		mux.HandleFunc("/command", mustAuth(commandHandler))
		mux.HandleFunc("/commands", mustAuth(commandsHandler))
	} else {
		disabled := func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "disabled, see -console flag", http.StatusNotImplemented)
			return
		}
		mux.HandleFunc("/console", disabled)
		mux.HandleFunc("/command", disabled)
		mux.HandleFunc("/commands", disabled)
	}

	return nil
}
