// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"

	"github.com/peterh/liner"
	"golang.org/x/crypto/bcrypt"
)

type PasswordEntry struct {
	Path     string `json:"path"`
	Username string `json:"username"`
	Password []byte `json:"password"`
}

var passwords = []PasswordEntry{}

func (p PasswordEntry) Match(username, password string) bool {
	if username != p.Username {
		return false
	}

	err := bcrypt.CompareHashAndPassword(p.Password, []byte(password))
	return err == nil
}

func savePasswords(fname string) error {
	f, err := os.OpenFile(fname, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer f.Close()

	enc := json.NewEncoder(f)
	enc.SetIndent("", "\t")
	return enc.Encode(&passwords)
}

func parsePasswords(fname string) error {
	f, err := os.Open(fname)
	if err != nil {
		return err
	}
	defer f.Close()

	return json.NewDecoder(f).Decode(&passwords)
}

func mustAuth(f http.HandlerFunc) http.HandlerFunc {
	// every authenticated route also refuses namespaces that don't exist
	f = requireNamespace(f)

	return func(w http.ResponseWriter, r *http.Request) {
		// An escaped "/" can hide a ".." from the mux, and minimega expands
		// patterns. The rules would then see a different path than minimega.
		if len(passwords) > 0 && (r.URL.Path != cleanPath(r.URL.Path) || strings.ContainsAny(tablePath(r), `*?[\`)) {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}

		if !authorized(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="minimega"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		f(w, r)
	}
}

// authorized reports whether the password rules let r pass. The rules for the
// path with the namespace decide. If there are none, the rules for the path
// without it decide. If there are none, r needs no login. There are exceptions:
//   - The console, the files, and the list of the namespaces are the same in each
//     namespace. The rules for the path without the namespace must also accept
//     the login.
//   - If the only rule for the path with the namespace is for a page with the name
//     of the namespace, such as /hosts, no login passes.
//   - A rule for a page, such as /hosts, also covers the namespace hosts2. It
//     decides only if no other rule covers r, with or without the namespace and
//     in any letter case.
//   - If no rule covers the path with the namespace, but a rule of the namespace
//     does in another letter case, no login passes. The same is true if no rule
//     covers r, but one does in another letter case.
func authorized(r *http.Request) bool {
	ns, nsPaths, paths := authPaths(r)

	refused := false
	var rules, pageRules, plainRules []PasswordEntry
	for _, entry := range passwords {
		if slices.ContainsFunc(paths, entry.covers) {
			plainRules = append(plainRules, entry)
		}

		page := strings.TrimSuffix(entry.Path, "/")
		switch {
		case !slices.ContainsFunc(nsPaths, entry.covers):
			if strings.HasPrefix(entry.Path, ns+"/") && entry.coversOtherCase(nsPaths) {
				refused = true
			}
		case !isRoute(entry.Path):
			rules = append(rules, entry)
		case strings.HasPrefix(ns, page) && !strings.HasPrefix(ns+"/", page+"/"):
			// /hosts also covers the namespace hosts2
			pageRules = append(pageRules, entry)
		default:
			// /hosts is a rule for the page, and not for a namespace with
			// that name
			refused = true
		}
	}
	if len(rules) == 0 {
		if refused {
			return false
		}
		if !slices.ContainsFunc(passwords, func(entry PasswordEntry) bool { return entry.coversOtherCase(paths) }) {
			rules = pageRules
		}
	}

	username, password, ok := r.BasicAuth()
	accept := func(rules []PasswordEntry) bool {
		return ok && slices.ContainsFunc(rules, func(entry PasswordEntry) bool {
			return entry.Match(username, password)
		})
	}

	if len(rules) > 0 {
		return accept(rules) && (!isShared(paths[0]) || len(plainRules) == 0 || accept(plainRules))
	}
	if len(plainRules) > 0 {
		return accept(plainRules)
	}

	return !slices.ContainsFunc(passwords, func(entry PasswordEntry) bool {
		return entry.coversOtherCase(append(nsPaths, paths...))
	})
}

// isShared reports whether path, which has no namespace, is the same in each
// namespace. "/files" only redirects to "/files/".
func isShared(path string) bool {
	if path == "/files" {
		return false
	}
	switch page, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/"); page {
	case "console", "command", "commands", "files", "files.json", "namespaces", "namespaces.json":
		return true
	}
	return false
}

// covers reports whether the rule applies to path.
func (p PasswordEntry) covers(path string) bool {
	return strings.HasPrefix(path, p.Path)
}

// coversOtherCase reports whether the rule applies to one of paths without
// regard to letter case. minimega finds a VM by its name in lower case.
func (p PasswordEntry) coversOtherCase(paths []string) bool {
	return slices.ContainsFunc(paths, func(path string) bool {
		return strings.HasPrefix(strings.ToLower(path), strings.ToLower(p.Path))
	})
}

// tablePath returns the folder that r asks /files.json for.
func tablePath(r *http.Request) string {
	if r.URL.Path != "/files.json" {
		return ""
	}
	return r.URL.Query().Get("path")
}

// authPaths returns the paths that a rule can use for the resource of r: nsPaths
// with its namespace, if it has one, and paths without it. ns is the path of the
// namespace, such as /foo.
func authPaths(r *http.Request) (ns string, nsPaths, paths []string) {
	p := r.URL.Path
	if *f_namespace == "" {
		ns = r.URL.Query().Get("namespace")

		// indexHandler takes the namespace from the path
		if _, pattern := mux.Handler(r); ns == "" && pattern == "/" {
			if name, rest, ok := splitNamespace(r.URL); ok {
				ns, p = name, rest
			}
		}
	}

	paths = []string{p}
	if p == "/files.json" {
		// the last slash is for a rule such as /files/secret/
		paths = append(paths, "/files"+cleanPath(r.URL.Query().Get("path")+"/"))
	}
	if ns != "" {
		ns = cleanPath(ns)
		for _, p := range paths {
			nsPaths = append(nsPaths, ns+p)
		}
	}

	return ns, nsPaths, paths
}

// cleanPath returns the absolute path without "." and ".." elements and double
// slashes. It keeps the last slash, as http.ServeMux does.
func cleanPath(p string) string {
	res := path.Clean("/" + p)
	if strings.HasSuffix(p, "/") && res != "/" {
		res += "/"
	}

	return res
}

func bootstrap(fname string) error {
	input := liner.NewLiner()
	defer input.Close()

	first := true

	for {
		path := "/"
		if first {
			fmt.Println("Configure /")

			first = false
		} else {
			fmt.Println()
			fmt.Println("Add additional users (Ctrl-D when finished):")

			path2, err := input.Prompt("Path: ")
			if err == io.EOF {
				break
			} else if err != nil {
				return err
			}
			path = path2
		}

		username, err := input.Prompt("Username: ")
		if err == io.EOF {
			break
		} else if err != nil {
			return err
		}

		if username == "" {
			return errors.New("invalid username, must not be empty")
		}

		password, err := input.PasswordPrompt("Password: ")
		if err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		password2, err := input.PasswordPrompt("Confirm Password: ")
		if err == io.EOF {
			break
		} else if err != nil {
			return err
		}

		if password == "" {
			return errors.New("invalid password, must not be empty")
		}
		if password != password2 {
			return errors.New("passwords do not match")
		}

		hashed, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return err
		}

		passwords = append(passwords, PasswordEntry{
			Username: username,
			Password: hashed,
			Path:     path,
		})
	}

	// user Ctrl-D -- start new line
	fmt.Println()

	log.Info("bootstrap complete, saving...")

	if len(passwords) == 0 {
		return errors.New("no passwords recorded")
	}

	return savePasswords(fname)
}
