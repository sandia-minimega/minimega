// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

// package vmconfig reads in a config file for the vmbetter tool.
// vmconfig config files use valid Go syntax and are parsed by a go lexical
// scanner.
//
// See example.conf in the vmconfig source tree for an example.
package vmconfig

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/scanner"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Config contains a complete vmconfig configuration and is returned by
// ReadConfig. Config also contains the vmconfig parameters, in depth-first
// order of any parents inherited by the top level config.
type Config struct {
	Path       string   // path to the head config file (passed to vmbetter)
	Parents    []string // paths to all dependent config files in order
	Packages   []string // list of in order packages to include (although order shouldn't matter)
	Overlays   []string // reverse order list of overlays
	Postbuilds []string // post build commands

	Constraints []string // constraints used when parsing file
}

// matches tests whether c matches all the constraints. A constraint "!x" matches
// when x is not a constraint of c.
func (c *Config) matches(constraints []string) bool {
	for _, v := range constraints {
		name, negated := strings.CutPrefix(v, "!")
		if negated && (name == "" || strings.ContainsAny(name, "!,")) {
			// not a single constraint name
			return false
		}

		if slices.Contains(c.Constraints, name) == negated {
			return false
		}
	}

	return true
}

// Read config returns a Config object with the config file parameters and any
// parents. Config is invalid on any non-nil error.
func ReadConfig(path string, constraints ...string) (c Config, err error) {
	c.Path = path
	c.Constraints = constraints
	err = read(path, "", nil, &c)
	return
}

// errReader reads from r and keeps the first error that is not io.EOF.
type errReader struct {
	r   io.Reader
	err error
}

func (e *errReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF && e.err == nil {
		e.err = err
	}

	return n, err
}

// source is a config file and the directory it is read from. Through a symlink,
// a file can be in two directories and have different parents in each.
type source struct {
	file, dir os.FileInfo
}

// reentrant read routine. Will be called recursively if a 'parents' key exists in the config file
// chain holds the files being read, from the head config to prev.
func read(path, prev string, chain []source, c *Config) error {
	f, err := os.Open(path)
	if err != nil {
		// file doesn't exist, let's try some path magic
		if strings.Contains(err.Error(), "no such file") && prev != "" {
			// maybe the parent is relative to the prev file
			path2 := filepath.Join(filepath.Dir(prev), path)

			f, err = os.Open(path2)
			if err != nil {
				return err
			}

			log.Warn("could not find %v, but found %v, using that instead", path, path2)
			path = path2
		} else {
			return err
		}
	}
	defer f.Close()

	file, err := f.Stat()
	dir, dirErr := os.Stat(filepath.Dir(path))
	if err := errors.Join(err, dirErr); err != nil {
		return err
	}
	for _, p := range chain {
		if os.SameFile(p.file, file) && os.SameFile(p.dir, dir) {
			return fmt.Errorf("config %v is its own parent", path)
		}
	}
	chain = append(chain, source{file, dir})

	return parse(f, path, chain, c)
}

// parse reads the config at path from f into c. chain holds the files being
// read, including this one.
func parse(f io.Reader, path string, chain []source, c *Config) error {
	// keep the read error, which the scanner only prints
	r := &errReader{r: f}

	var s scanner.Scanner
	s.Init(r)
	s.Filename = path
	s.Mode ^= scanner.SkipComments // don't skip comments

	// the scanner returns an unterminated string or comment as a normal token
	var noEnd error
	s.Error = func(s *scanner.Scanner, msg string) {
		pos := s.Position
		if !pos.IsValid() {
			pos = s.Pos()
		}

		if r.err == nil && strings.HasSuffix(msg, "not terminated") {
			noEnd = fmt.Errorf("%v malformed config: %s", pos, msg)
			return
		}
		fmt.Fprintf(os.Stderr, "%s: %s\n", pos, msg)
	}

	var constraints []string

	for tok := s.Scan(); tok != scanner.EOF; tok = s.Scan() {
		if noEnd != nil {
			return noEnd
		}

		if tok == scanner.Comment {
			// look for +build tags
			txt := s.TokenText()
			if !strings.HasPrefix(txt, "// +build ") {
				continue
			}

			if constraints != nil {
				// that's odd, already have constraints
			}
			constraints = strings.Fields(txt)[2:]
			continue
		}

		if tok != scanner.Ident {
			return fmt.Errorf("%v malformed config: %s, expected identifier, got %s", s.Pos(), s.TokenText(), scanner.TokenString(tok))
		}
		k := s.TokenText()

		tok = s.Scan()
		if tok != '=' {
			return fmt.Errorf("%v malformed config: %s, expected '=', got %s", s.Pos(), s.TokenText(), scanner.TokenString(tok))
		}

		tok = s.Scan()
		if noEnd != nil {
			return noEnd
		}
		if tok != scanner.String && tok != scanner.RawString {
			return fmt.Errorf("%v malformed config %s, expected string, got %s", s.Pos(), s.TokenText(), scanner.TokenString(tok))
		}

		// after a read error, the string can be unterminated
		v := s.TokenText()
		v = strings.TrimSuffix(v[1:], v[:1])
		d := strings.Fields(v)

		if !c.matches(constraints) {
			log.Info("%v skipping %v, does not match constraints", s.Pos(), k)
			constraints = nil
			continue
		}

		switch k {
		case "parents":
			for _, i := range d {
				log.Infoln("reading config:", i)
				err := read(i, path, chain, c)
				c.Parents = append(c.Parents, i)
				if err != nil {
					return err
				}
			}
		case "packages":
			c.Packages = append(c.Packages, d...)
		case "overlay":
			// trim any trailing "/"
			for i, j := range d {
				d[i] = strings.TrimRight(j, "/")

				// if not absolute, the overlay should be a relative path from
				// the directory containing this config
				if !filepath.IsAbs(d[i]) {
					d[i] = filepath.Join(filepath.Dir(path), d[i])
				}
				d[i] = findOverlay(d[i], filepath.Dir(path))
			}
			c.Overlays = append(c.Overlays, d...)
		case "postbuild":
			c.Postbuilds = append(c.Postbuilds, v)
		default:
			return fmt.Errorf("invalid key %s", k)
		}
	}
	return r.err
}

// findOverlay returns overlay. If it does not exist but dir, the directory of
// its config, has an entry with the same name, findOverlay returns that one.
func findOverlay(overlay, dir string) string {
	if _, err := os.Stat(overlay); !os.IsNotExist(err) {
		return overlay
	}

	near := filepath.Join(dir, filepath.Base(overlay))
	if _, err := os.Stat(near); err != nil {
		return overlay
	}
	log.Warn("could not find %v, but found %v, using that instead", overlay, near)

	return near
}
