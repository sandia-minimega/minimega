// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"flag"
	"fmt"
	"io/ioutil"
	"net/http"
	"path/filepath"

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

func main() {
	var err error

	flag.Usage = usage
	flag.Parse()

	log.Init()

	// flag stops at the first argument that is not a flag and ignores the
	// flags after it, such as -passwords.
	if flag.NArg() != 0 {
		log.Fatal("unexpected argument %q: miniweb takes only flags", flag.Arg(0))
	}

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

	files, err := ioutil.ReadDir(*f_root)
	if err != nil {
		log.Fatalln(err)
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

	server := &http.Server{
		Addr:    *f_addr,
		Handler: mux,
	}

	if *f_cert != "" && *f_key != "" {
		log.Info("serving HTTPS on %v", *f_addr)
		log.Fatalln(server.ListenAndServeTLS(*f_cert, *f_key))
	}
	if *f_cert != "" || *f_key != "" {
		log.Fatalln("must specify both cert and key files to enable TLS")
	}

	log.Info("serving HTTP on %v", *f_addr)
	log.Fatalln(server.ListenAndServe())
}
