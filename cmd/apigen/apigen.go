// Copyright 2015-2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

// apigen creates API documentation by invoking minimega's JSON API output
// (-cli) and applying the data to a Markdown template. The build script invokes
// it before the documentation is built.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var (
	f_template = flag.String("template", "", "api generation template")
	f_bin      = flag.String("bin", "", "binary to extract json api doc from")
	f_sections = flag.String("sections", "", "CSV of section names")
)

type apigen struct {
	Date     string
	Sections map[string][]*minicli.Handler
}

func markdownEscape(s string) string {
	lines := strings.Split(s, "\n")
	replacer := strings.NewReplacer("<", "&lt;", ">", "&gt;")

	for i, line := range lines {
		if strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "    ") {
			continue
		}

		line = replacer.Replace(line)
		if strings.HasPrefix(line, "#") {
			line = `\` + line
		}
		lines[i] = line
	}

	return strings.Join(lines, "\n")
}

func main() {
	flag.Parse()

	log.Init()

	if *f_bin == "" {
		log.Fatalln("must specify binary")
	}

	if *f_template == "" {
		log.Fatalln("must specify template")
	}

	log.Debug("using binary: %v", *f_bin)
	log.Debug("using doc template: %v", *f_template)

	handlers, err := loadHandlers(*f_bin)
	if err != nil {
		log.Fatalln(err)
	}
	doc, err := generate(handlers, strings.Split(*f_sections, ","), *f_template, time.Now())
	if err != nil {
		log.Fatalln(err)
	}
	if _, err := fmt.Println(doc); err != nil {
		log.Fatalln(err)
	}
}

// loadHandlers returns the handlers that "bin -cli" prints.
func loadHandlers(bin string) ([]*minicli.Handler, error) {
	// invoke minimega and get the doc json
	cmd := exec.Command(bin, "-cli")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	doc, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("error running `minimega -cli`: %s: %s", err, stderr.String())
	}
	log.Debug("got doc: %v", string(doc))

	// decode the JSON for our template
	var handlers []*minicli.Handler
	err = json.Unmarshal(doc, &handlers)

	return handlers, err
}

// generate renders the template file tmpl for handlers. Each handler goes in
// the first section that its prefix starts with.
func generate(handlers []*minicli.Handler, sections []string, tmpl string, date time.Time) (string, error) {
	api := apigen{
		Date:     date.Format("2 January 2006"),
		Sections: map[string][]*minicli.Handler{},
	}

	// sort handlers
	sort.Slice(handlers, func(i, j int) bool { return handlers[i].SharedPrefix < handlers[j].SharedPrefix })

	// collapse handlers based on SharedPrefix
	matched := 0
	for i := range handlers {
		j := i - matched

		if j > 0 && handlers[j].SharedPrefix == handlers[j-1].SharedPrefix {
			handlers[j-1].Patterns = append(handlers[j-1].Patterns, handlers[j].Patterns...)
			handlers[j-1].HelpShort += "\n" + handlers[j].HelpShort
			handlers[j-1].HelpLong += "\n" + handlers[j].HelpLong

			// delete matched handler
			handlers = append(handlers[:j], handlers[j+1:]...)
			matched++
		}
	}

	for _, s := range sections {
		if _, ok := api.Sections[s]; ok {
			continue // duplicate section
		}
		matches := []*minicli.Handler{}

		for i := range handlers {
			j := i - len(matches)
			p := handlers[j].SharedPrefix

			if strings.HasPrefix(p, "clear") {
				p = strings.TrimPrefix(p, "clear ")
			}

			if strings.HasPrefix(p, s) {
				matches = append(matches, handlers[j])

				// delete matched handler
				handlers = append(handlers[:j], handlers[j+1:]...)
			}
		}

		log.Info("found %v matches for section %v", len(matches), s)

		if len(matches) == 0 {
			log.Warn("no matches found for section: %v", s)
		}

		api.Sections[s] = matches
	}

	// add section for unmatched handlers
	if len(handlers) > 0 {
		api.Sections[""] = handlers
	}

	// run the template
	var out bytes.Buffer
	t, err := template.New(filepath.Base(tmpl)).Funcs(template.FuncMap{
		"markdownEscape": markdownEscape,
	}).ParseFiles(tmpl)
	if err != nil {
		return "", err
	}
	err = t.Execute(&out, api)

	return out.String(), err
}
