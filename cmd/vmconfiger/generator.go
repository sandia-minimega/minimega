// Copyright 2016-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"text/template"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"golang.org/x/tools/go/packages"
)

const Default = "Default: "

type Field struct {
	Field      string   // name of the field in the struct
	ConfigName string   // canonical public name of the field in the CLI
	Aliases    []string // alternate public names accepted by generated code
	Type       string   // field type
	Doc        string   // field documentation
	Default    string   // default value, parsed from doc
	Validate   string   // name of function to validate argument
	Suggest    string   // name of function to use for Suggest

	// ValidateUnlocked runs Validate before the handler takes configLock, for
	// a check that runs a program
	ValidateUnlocked bool

	Path   bool // if filepath should be checked
	Signed bool // for int64 vs uint64
}

type Fields []Field

func (f Fields) Len() int           { return len(f) }
func (f Fields) Swap(i, j int)      { f[i], f[j] = f[j], f[i] }
func (f Fields) Less(i, j int) bool { return f[i].Field < f[j].Field }

type Generator struct {
	types []string
	pkgs  []*packages.Package
	buf   bytes.Buffer

	template *template.Template

	// mapping from type to list of fields
	fields map[string][]Field
}

func (g *Generator) Printf(format string, args ...interface{}) {
	fmt.Fprintf(&g.buf, format, args...)
}

func (g *Generator) Execute(name string, data interface{}) {
	if err := g.template.ExecuteTemplate(&g.buf, name, data); err != nil {
		log.Error("executing %v: %v", name, err)
	}
}

// Format returns the gofmt-ed contents of the Generator's buffer.
func (g *Generator) Format() []byte {
	src, err := format.Source(g.buf.Bytes())
	if err != nil {
		// Should never happen, but can arise when developing this code.
		// The user can compile the output to see the error.
		log.Error("invalid Go generated: %s", err)
		log.Error("compile the package to analyze the error")
		return g.buf.Bytes()
	}

	return src
}

func (g *Generator) Run() error {
	t := template.Must(template.New("header").Parse(headerTemplate))
	template.Must(t.New("funcs").Parse(funcsTemplate))
	template.Must(t.New("clear").Parse(clearTemplate))
	// template name must match the type it intends to generate
	template.Must(t.New("int64").Parse(numTemplate))
	template.Must(t.New("uint64").Parse(numTemplate))
	template.Must(t.New("bool").Parse(boolTemplate))
	template.Must(t.New("string").Parse(stringTemplate))
	template.Must(t.New("slice").Parse(sliceTemplate))
	template.Must(t.New("map").Parse(mapTemplate))

	g.template = t

	for _, pkg := range g.pkgs {
		if err := checkTypes(pkg); err != nil {
			return err
		}

		// Print the header and package clause.
		g.Execute("header", struct {
			Args, Package string
		}{
			Args:    strings.Join(os.Args[1:], " "),
			Package: pkg.Name,
		})

		g.fields = map[string][]Field{}

		for _, file := range pkg.Syntax {
			log.Debug("inspecting %v", file.Name)
			ast.Inspect(file, g.handleNode)
		}

		if len(g.fields) > 0 {
			var fields Fields
			for _, f := range g.fields {
				fields = append(fields, f...)
			}
			sort.Sort(fields)
			g.Execute("clear", fields)
		}

		g.Printf("}\n")

		if len(g.fields) > 0 {
			g.Execute("funcs", g.fields)
		}
	}

	return nil
}

func (g *Generator) handleNode(node ast.Node) bool {
	decl, ok := node.(*ast.GenDecl)
	if !ok || decl.Tok != token.TYPE {
		return true
	}

	for _, spec := range decl.Specs {
		tspec := spec.(*ast.TypeSpec)

		var match bool
		for _, v := range g.types {
			if v == tspec.Name.Name {
				match = true
			}
		}
		if !match {
			log.Debug("skipping %v", tspec.Name)
			return true
		}

		strct, ok := tspec.Type.(*ast.StructType)
		if !ok {
			log.Fatal("%v is not a struct", tspec.Name)
		}

		log.Info("found %v", tspec.Name)
		strctName := tspec.Name.String()

		for _, field := range strct.Fields.List {
			log.Info("%#v", field)
			name := field.Names[0].Name
			if !ast.IsExported(name) {
				continue
			}
			doc := field.Doc.Text()
			var tag reflect.StructTag
			if field.Tag != nil {
				v, _ := strconv.Unquote(field.Tag.Value)
				tag = reflect.StructTag(v)
			}

			configName := tag.Get("config")
			if configName == "" {
				configName = name
				if strings.Contains(name, "Path") {
					// trim both path and paths, should only contain one
					configName = strings.TrimSuffix(configName, "Path")
					configName = strings.TrimSuffix(configName, "Paths")
				}
				configName = camelToHyphenated(configName)
			}

			pathCheck := strings.Contains(name, "Path")
			if tag.Get("path") == "false" {
				pathCheck = false
			}

			aliases := splitCSVTag(tag.Get("alias"))

			switch typ := field.Type.(type) {
			case *ast.Ident:
				var zero string
				var unhandled bool
				var signed bool

				switch typ.Name {
				case "string":
					zero = getDefault(doc, `""`)
				case "int64":
					signed = true
					zero = getDefault(doc, `0`)
				case "uint64":
					zero = getDefault(doc, `0`)
				case "bool":
					zero = getDefault(doc, `false`)
				case "BondConfigs":
					zero = getDefault(doc, `BondConfigs{}`)
					unhandled = true
				case "DiskConfigs":
					zero = getDefault(doc, `DiskConfigs{}`)
					unhandled = true
				case "NetConfigs":
					zero = getDefault(doc, `NetConfigs{}`)
					unhandled = true
				case "QemuOverrides":
					zero = getDefault(doc, `QemuOverrides{}`)
					unhandled = true
				default:
					log.Error("unhandled type: %v", typ)
					unhandled = true
					zero = "nil"
				}

				f := Field{
					Field:      name,
					ConfigName: configName,
					Aliases:    aliases,
					Type:       typ.Name,
					Default:    zero,
					Validate:   tag.Get("validate"),
					Suggest:    tag.Get("suggest"),
					Doc:        doc,
					Signed:     signed,
					Path:       pathCheck,

					ValidateUnlocked: tag.Get("validate-unlocked") == "true",
				}

				log.Info("field: %#v", f)

				g.fields[strctName] = append(g.fields[strctName], f)

				if !unhandled {
					g.Execute(typ.Name, f)
				}
			case *ast.ArrayType:
				v, ok := typ.Elt.(*ast.Ident)
				if !ok || v.Name != "string" {
					log.Error("unhandled type: []%v", typ.Elt)
					g.fields[strctName] = append(g.fields[strctName], Field{
						Field:      name,
						ConfigName: configName,
						Aliases:    aliases,
						Default:    "nil",
						Validate:   tag.Get("validate"),
						Suggest:    tag.Get("suggest"),
						Doc:        doc,
						Path:       pathCheck,
					})

					continue
				}

				zero := getDefault(doc, "")
				if f := strings.Fields(zero); len(f) > 0 {
					for i := range f {
						f[i] = strings.TrimSuffix(f[i], ",")
					}
					zero = fmt.Sprintf("[]string{%v}", strings.Join(f, ","))
				} else {
					zero = "nil"
				}

				f := Field{
					Field:      name,
					ConfigName: configName,
					Aliases:    aliases,
					Type:       "slice",
					Default:    zero,
					Validate:   tag.Get("validate"),
					Suggest:    tag.Get("suggest"),
					Doc:        doc,
					Path:       pathCheck,
				}

				g.fields[strctName] = append(g.fields[strctName], f)
				g.Execute("slice", f)
			case *ast.MapType:
				v, ok := typ.Key.(*ast.Ident)
				v2, ok2 := typ.Value.(*ast.Ident)
				if !ok || v.Name != "string" || !ok2 || v2.Name != "string" {
					log.Error("unhandled type: %v", typ)
					g.fields[strctName] = append(g.fields[strctName], Field{
						Field:      name,
						ConfigName: configName,
						Aliases:    aliases,
						Default:    "nil",
						Validate:   tag.Get("validate"),
						Suggest:    tag.Get("suggest"),
						Doc:        doc,
						Path:       pathCheck,
					})

					continue
				}

				zero := "nil"
				d := getDefault(doc, "")

				if d == "empty map" {
					zero = "make(map[string]string)"
				} else if f := strings.Fields(d); len(f) > 0 {
					for i := range f {
						f[i] = strings.TrimSuffix(f[i], ",")
					}
					zero = fmt.Sprintf("map[string]string{%v}", strings.Join(f, ","))
				}

				f := Field{
					Field:      name,
					ConfigName: configName,
					Aliases:    aliases,
					Type:       "map",
					Default:    zero,
					Validate:   tag.Get("validate"),
					Suggest:    tag.Get("suggest"),
					Doc:        doc,
					Path:       pathCheck,
				}

				g.fields[strctName] = append(g.fields[strctName], f)
				g.Execute("map", f)
			case *ast.StructType:
				log.Error("unhandled struct type for %v: %v", name, typ)
				g.fields[strctName] = append(g.fields[strctName], Field{
					Field:      name,
					ConfigName: configName,
					Aliases:    aliases,
					Doc:        doc,
					Default:    "nil",
				})
			default:
				log.Error("unhandled type for %v: %v", name, typ)
				g.fields[strctName] = append(g.fields[strctName], Field{
					Field:      name,
					ConfigName: configName,
					Aliases:    aliases,
					Doc:        doc,
					Default:    "nil",
				})
			}
		}
	}

	return false
}

// getDefault parses out the "Default: X" in s. If no default is found, d is
// returned instead.
func getDefault(s, d string) string {
	if strings.Contains(s, Default) {
		return strings.TrimSpace(s[strings.Index(s, Default)+len(Default):])
	}

	return d
}

func splitCSVTag(s string) []string {
	if s == "" {
		return nil
	}

	parts := strings.Split(s, ",")
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
