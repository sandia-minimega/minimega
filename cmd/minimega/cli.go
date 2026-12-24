// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.
//
// David Fritz <djfritz@sandia.gov>

package main

import (
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"github.com/sandia-minimega/minimega/v2/pkg/minipager"

	"github.com/peterh/liner"
)

type commands struct {
	in  []*minicli.Command
	out chan minicli.Responses
}

// Prevents multiple commands from running at the same time
var cmdChannel chan commands

type wrappedCLIFunc func(*Namespace, *minicli.Command, *minicli.Response) error
type wrappedSuggestFunc func(*Namespace, string, string) []string

// cliSetup registers all the minimega handlers
func cliSetup() {
	minicli.Preprocessor = cliPreprocessor

	registerHandlers("bridge", bridgeCLIHandlers)
	registerHandlers("capture", captureCLIHandlers)
	registerHandlers("cc", ccCLIHandlers)
	registerHandlers("deploy", deployCLIHandlers)
	registerHandlers("disk", diskCLIHandlers)
	registerHandlers("dnsmasq", dnsmasqCLIHandlers)
	registerHandlers("dot", dotCLIHandlers)
	registerHandlers("external", externalCLIHandlers)
	registerHandlers("history", historyCLIHandlers)
	registerHandlers("host", hostCLIHandlers)
	registerHandlers("io", ioCLIHandlers)
	registerHandlers("log", logCLIHandlers)
	registerHandlers("meshage", meshageCLIHandlers)
	registerHandlers("misc", miscCLIHandlers)
	registerHandlers("namespace", namespaceCLIHandlers)
	registerHandlers("nuke", nukeCLIHandlers)
	registerHandlers("optimize", optimizeCLIHandlers)
	registerHandlers("qos", qosCLIHandlers)
	registerHandlers("router", routerCLIHandlers)
	registerHandlers("shell", shellCLIHandlers)
	registerHandlers("vlans", vlansCLIHandlers)
	registerHandlers("vm", vmCLIHandlers)
	registerHandlers("vmconfig", vmconfigCLIHandlers)
	registerHandlers("vmconfiger", vmconfigerCLIHandlers)
	registerHandlers("vnc", vncCLIHandlers)
	registerHandlers("plumb", plumbCLIHandlers)

	cmdChannel = make(chan commands)
	go cmdProcessor()
}

func cmdProcessor() {
	for cmd := range cmdChannel {
		go func(cmd commands) {
			defer close(cmd.out)

			for _, c := range cmd.in {
				forward(minicli.ProcessCommand(c), cmd.out)
			}
		}(cmd)
	}
}

// registerHandlers registers all the provided handlers with minicli, panicking
// if any of the handlers fail to register.
func registerHandlers(name string, handlers []minicli.Handler) {
	for i := range handlers {
		if err := minicli.Register(&handlers[i]); err != nil {
			log.Fatal("invalid handler, %s:%d -- %v", name, i, err)
		}
	}
}

// wrapSimpleCLI wraps handlers that return a single response. This greatly
// reduces boilerplate code with minicli handlers.
func wrapSimpleCLI(fn wrappedCLIFunc) minicli.CLIFunc {
	return func(c *minicli.Command, respChan chan<- minicli.Responses) {
		ns := resolveNamespace(c)

		resp := &minicli.Response{Host: hostname}
		if err := fn(ns, c, resp); err != nil {
			resp.Error = err.Error()
		}

		respChan <- minicli.Responses{resp}
	}
}

// errResp creates a minicli.Responses from a single error.
func errResp(err error) minicli.Responses {
	resp := &minicli.Response{
		Host: hostname,
	}

	if err != nil {
		resp.Error = err.Error()
	}

	return minicli.Responses{resp}
}

// wrapBroadcastCLI is a namespace-aware wrapper for VM commands that
// broadcasts the command to all hosts in the namespace and collects all the
// responses together.
func wrapBroadcastCLI(fn wrappedCLIFunc) minicli.CLIFunc {
	// for the `local` behavior
	localFunc := wrapSimpleCLI(fn)

	return func(c *minicli.Command, respChan chan<- minicli.Responses) {
		ns := resolveNamespace(c)

		// Wrapped commands have two behaviors:
		//   `fan out` -- send the command to all hosts in the active namespace
		//   `local`   -- invoke the underlying handler
		// We use the source field to track whether we have already performed
		// the `fan out` phase for this command. By default, the source is the
		// empty string so the source will not match the active namespace and
		// we will perform the `fan out` phase. We set the source to the active
		// namespace so that when we send the command via mesh, the source will
		// be propagated and they will execute the `local` behavior.
		if c.Source != "" {
			localFunc(c, respChan)
			return
		}

		res := minicli.Responses{}

		for resps := range runCommands(namespaceCommands(ns, c)...) {
			// TODO: we are flattening commands that return multiple responses
			// by doing this... should we implement proper buffering? Only a
			// problem if commands that return multiple responses are wrapped
			// by this (which *currently* is not the case).
			for _, resp := range resps {
				res = append(res, resp)
			}
		}

		respChan <- res
	}
}

// requireHosts wraps fn to return an error in a namespace with no hosts, where
// a command that fans out does nothing. The check is only on the node where the
// user ran the command.
func requireHosts(fn minicli.CLIFunc) minicli.CLIFunc {
	return func(c *minicli.Command, respChan chan<- minicli.Responses) {
		if c.Source == "" && len(resolveNamespace(c).hostSet()) == 0 {
			respChan <- errResp(errors.New("namespace has no hosts"))
			return
		}

		fn(c, respChan)
	}
}

// wrapVMTargetCLI is a namespace-aware wrapper for VM commands that target one
// or more VMs. This is used by commands like `vm start` and `vm kill`.
func wrapVMTargetCLI(fn wrappedCLIFunc) minicli.CLIFunc {
	// for the `local` behavior
	localFunc := wrapSimpleCLI(fn)

	return requireHosts(func(c *minicli.Command, respChan chan<- minicli.Responses) {
		ns := resolveNamespace(c)

		// See note in wrapBroadcastCLI.
		if c.Source != "" {
			localFunc(c, respChan)
			return
		}

		res := minicli.Responses{}
		var ok bool

		var notFound string

		for resps := range runCommands(namespaceCommands(ns, c)...) {
			for _, resp := range resps {
				ok = ok || (resp.Error == "")

				if isVMNotFound(resp.Error) {
					notFound = resp.Error
				} else {
					// Record successes and unexpected errors
					res = append(res, resp)
				}
			}
		}

		if !ok && len(res) == 0 {
			// Presumably, we weren't able to find the VM
			respChan <- errResp(errors.New(notFound))
			return
		}

		respChan <- res
	})
}

func wrapSuggest(fn wrappedSuggestFunc) minicli.SuggestFunc {
	return func(raw, val, prefix string) []string {
		if attached != nil {
			return attached.Suggest(raw)
		}

		return fn(suggestNamespace(raw), val, prefix)
	}
}

// suggestNamespace returns the namespace of a line that starts with "namespace
// <name>", or the last one of "namespace <name> namespace <name>". For another
// line, or for a name that does not exist, it returns the active namespace.
func suggestNamespace(line string) *Namespace {
	var name string
	for rest, ok := strings.CutPrefix(line, "namespace "); ok; rest, ok = strings.CutPrefix(rest, "namespace ") {
		name, rest, _ = strings.Cut(rest, " ")
	}

	for _, ns := range allNamespaces() {
		if ns.Name == strings.Trim(name, `"`) {
			return ns
		}
	}

	return GetNamespace()
}

func wrapVMSuggest(mask VMState, wild bool) minicli.SuggestFunc {
	return wrapSuggest(func(ns *Namespace, val, prefix string) []string {
		// only make suggestions for VM field
		if val != "vm" {
			return nil
		}

		return cliVMSuggest(ns, prefix, mask, wild)
	})
}

// wrapHostnameSuggest creates a completion function, wrapping
// cliHostnameSuggest.
func wrapHostnameSuggest(local, direct, wild bool) minicli.SuggestFunc {
	return wrapSuggest(func(ns *Namespace, val, prefix string) []string {
		// somewhat hacky... currently only two names for placeholders and
		// unlikely to be too many more.
		if val != "hostname" && val != "value" {
			return nil
		}

		return cliHostnameSuggest(prefix, local, direct, wild)
	})
}

// envCompleter completes environment variables
func envCompleter(s string) []string {
	// handle that begin with a '$' and complete based on the
	// available env variables
	if !strings.HasPrefix(s, "$") {
		return nil
	}

	prefix := strings.TrimPrefix(s, "$")

	var res []string

	for _, env := range os.Environ() {
		k := strings.SplitN(env, "=", 2)[0]
		if strings.HasPrefix(k, prefix) {
			res = append(res, "$"+k)
		}
	}

	return res
}

// fileCompleter completes the last part of path and keeps the folder as typed.
func fileCompleter(path string) []string {
	var res []string

	dir, prefix := filepath.Split(path)

	files, _ := ioutil.ReadDir(filepath.Clean(dir))
	for _, f := range files {
		if strings.HasPrefix(f.Name(), prefix) {
			name := dir + f.Name()

			if f.IsDir() {
				name += string(os.PathSeparator)
			}

			res = append(res, name)
		}
	}

	return res
}

// lastTerm returns the offset and the value of the term at the end of line, as
// minicli reads it. The term can have an open quote. ok is false if line ends
// between terms.
func lastTerm(line string) (start int, term string, ok bool) {
	var b strings.Builder
	var quote rune
	var escaped bool

	for i, r := range line {
		if quote == 0 && !escaped && unicode.IsSpace(r) {
			b.Reset()
			ok = false
			continue
		}

		if !ok {
			start, ok = i, true
		}

		switch {
		case escaped:
			if i := strings.IndexRune("rnt", r); i >= 0 {
				r = rune("\r\n\t"[i])
			}
			b.WriteRune(r)
			escaped = false
		case r == '\\':
			escaped = true
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '"' || r == '\''):
			quote = r
		default:
			b.WriteRune(r)
		}
	}

	return start, b.String(), ok
}

func cliCompleter(line string) []string {
	// prep creates new results that are line + suggestion + whitespace
	prep := func(line string, s []string, quote func(string) string) []string {
		if len(s) == 0 {
			return s
		}

		sort.Strings(s)

		r := make([]string, len(s))
		for i := range s {
			r[i] = line + quote(s[i])
			if !strings.HasSuffix(s[i], string(os.PathSeparator)) {
				r[i] += " "
			}
		}

		return r
	}
	asIs := func(s string) string { return s }

	// completing commands has the highest priority
	suggest := minicli.Suggest(line)
	if len(suggest) > 0 {
		// remove the last term from the line
		line := strings.TrimRightFunc(line, func(r rune) bool {
			return !unicode.IsSpace(r)
		})

		return prep(line, suggest, asIs)
	}

	start, last, ok := lastTerm(line)
	if ok && last != "" {
		// completing partial word
		suggest = append(suggest, envCompleter(last)...)
		suggest = append(suggest, iomCompleter(last)...)
		suggest = append(suggest, fileCompleter(last)...)
	} else {
		// last resort, complete files from the files directory
		if !ok {
			start = len(line)
		}
		suggest = append(suggest, fileCompleter(filepath.Clean(*f_iomBase)+string(os.PathSeparator))...)
	}

	// The prompt shows the common prefix of the results, so quote all or none.
	quote := asIs
	if line[start:] != last || slices.ContainsFunc(suggest, func(s string) bool { return quoteArg(s) != s }) {
		quote = forceQuoteArg
	}

	return prep(line[:start], suggest, quote)
}

// forward receives minicli.Responses from in and forwards them to out.
func forward(in <-chan minicli.Responses, out chan<- minicli.Responses) {
	for v := range in {
		out <- v
	}
}

// consume reads all responses, returning the first error it encounters. Will
// always drain the channel before returning.
func consume(in <-chan minicli.Responses) error {
	var err error

	for resps := range in {
		for _, resp := range resps {
			if resp.Error != "" && err == nil {
				err = errors.New(resp.Error)
			}
		}
	}

	return err
}

// runCommands wraps minicli.ProcessCommand for multiple commands, combining
// their outputs into a single channel.
func runCommands(cmd ...*minicli.Command) <-chan minicli.Responses {
	c := commands{in: cmd, out: make(chan minicli.Responses)}

	cmdChannel <- c
	return c.out
}

// namespaceCommands creates commands to run the given command on all hosts in
// the namespace including the special case where localhost is included in the
// list. All commands will be prefixed with "namespace <name>", have their
// source set to the namespace name, and be record false.
func namespaceCommands(ns *Namespace, cmd *minicli.Command) []*minicli.Command {
	var hosts []string
	for host := range ns.hostSet() {
		hosts = append(hosts, host)
	}

	return namespaceHostCommands(ns, hosts, cmd)
}

// namespaceHostCommands is like namespaceCommands, but runs the command only
// on the given hosts of the namespace.
func namespaceHostCommands(ns *Namespace, hosts []string, cmd *minicli.Command) []*minicli.Command {
	var cmds = []*minicli.Command{}

	var peers []string

	for _, host := range hosts {
		if host == hostname {
			// Create a deep copy of the command by recompiling it
			cmd2 := minicli.MustCompile(cmd.Original)
			cmds = append(cmds, cmd2)
		} else {
			// Quote the hostname in case there are spaces
			peers = append(peers, strconv.Quote(host))
		}
	}

	if len(peers) > 0 {
		targets := strings.Join(peers, ",")

		// use `%q` to quote the namespace name in case there are spaces,
		// targets and original command should be fine as-is
		cmd2 := minicli.MustCompilef("mesh send %v namespace %q %v", targets, ns.Name, cmd.Original)
		cmds = append(cmds, cmd2)
	}

	for _, cmd2 := range cmds {
		cmd2.SetSource(ns.Name)
		cmd2.SetNamespace(ns.Name)
		cmd2.SetRecord(false)
		cmd2.SetPreprocess(cmd.Preprocess)
	}

	return cmds
}

// prompter is the part of liner.State that cliLocal uses.
type prompter interface {
	Prompt(string) (string, error)
	AppendHistory(string)
	SetCtrlCAborts(bool)
	SetTabCompletionStyle(liner.TabStyle)
	SetCompleter(liner.Completer)
}

// promptRetryDelay is the pause after a failed read of the command line.
var promptRetryDelay = time.Second

// local command line interface, wrapping readline
func cliLocal(input prompter) {
	input.SetCtrlCAborts(true)
	input.SetTabCompletionStyle(liner.TabPrints)
	input.SetCompleter(cliCompleter)

	tty := minipager.IsTerminal()
	failed := false

	for {
		ns := GetNamespace()

		prompt := fmt.Sprintf("minimega[%v]$ ", ns.Name)

		line, err := input.Prompt(prompt)
		if err == liner.ErrPromptAborted {
			continue
		} else if err == io.EOF {
			break
		} else if err != nil {
			// nohup gives a stdin that always fails, so log it one time
			if !failed {
				log.Error("unable to read the command line: %v", err)
				failed = true
			}

			time.Sleep(promptRetryDelay)
			continue
		}

		line = strings.TrimSpace(line)

		log.Debug("got line from stdin: `%v`", line)

		// skip blank lines
		if line == "" {
			continue
		}

		input.AppendHistory(line)

		// expand aliases
		line = minicli.ExpandAliases(line)

		cmd, err := minicli.Compile(line)
		if err != nil {
			log.Error("%v", err)
			//fmt.Printf("closest match: TODO\n")
			continue
		}

		// No command was returned, must have been a blank line or a comment
		// line. Either way, don't try to run a nil command.
		if cmd == nil {
			continue
		}

		// HAX: Don't record the read command
		if hasCommand(cmd, "read") {
			cmd.SetRecord(false)
		}

		// The namespace changed between when we prompted the user (and could
		// still change before we actually run the command).
		if ns != GetNamespace() {
			// TODO: should we abort the command?
			log.Warn("namespace changed between prompt and execution")
		}

		for resp := range runCommands(cmd) {
			// print the responses
			if tty {
				minipager.DefaultPager.Page(resp.String())
			} else {
				minipager.DefaultPager.Page(resp.FullString())
			}

			errs := resp.Error()
			if errs != "" {
				fmt.Fprintln(os.Stderr, errs)
			}
		}
	}
}

// downloadPath picks the destination of the download of u once, the way
// iomHelper maps a path under f_iomBase, so the cache lookup and the download
// agree.
func downloadPath(u *url.URL) string {
	rel := filepath.Clean(u.Path)
	if rel == *f_iomBase || strings.HasPrefix(rel, *f_iomBase+string(filepath.Separator)) {
		if r, err := filepath.Rel(*f_iomBase, rel); err == nil {
			rel = r
		}
	}

	// rel is cleaned from a rooted path, so ".." cannot climb out of
	// f_iomBase here.
	return filepath.Join(*f_iomBase, rel)
}

// renameOrReuse renames src to dst. It keeps a dst that exists, because another
// command or host can extract the same archive first.
func renameOrReuse(src, dst string) error {
	err := os.Rename(src, dst)
	if err != nil {
		if _, err2 := os.Stat(dst); err2 == nil {
			return nil
		}
	}

	return err
}

// specialFileType describes a file that is not a folder or a regular file.
func specialFileType(mode os.FileMode) string {
	switch {
	case mode&os.ModeSymlink != 0:
		return "a symbolic link"
	case mode&os.ModeDevice != 0:
		return "a device node"
	case mode&os.ModeNamedPipe != 0:
		return "a FIFO"
	case mode&os.ModeSocket != 0:
		return "a socket"
	}

	return "a special file"
}

// cliPreprocess performs expansion on a single string and returns the update
// string or an error.
func cliPreprocess(v string) (string, error) {
	// expand any ${var} or $var env variables
	v = os.ExpandEnv(v)

	u, err := url.Parse(v)
	for _, scheme := range []string{"file", "tar"} {
		// a file name, such as a#b or /a/100%.tar, is not a URL
		if n := len(scheme); len(v) > n && v[n] == ':' && strings.EqualFold(v[:n], scheme) {
			u, err = &url.URL{Scheme: scheme}, nil
		}
	}

	if err == nil {
		switch u.Scheme {
		case "file":
			// iomeshage files have a relative name ("file:name"). Leave
			// "file://path", such as a plumber file terminal, to the command.
			name := v[len("file:"):]
			if name == "" || name[0] == '/' {
				return v, nil
			}

			log.Debug("file preprocessor")
			return iomHelper(name, "")
		case "http", "https":
			log.Debug("http/s preprocessor")

			dst := downloadPath(u)
			if dst == filepath.Clean(*f_iomBase) {
				return "", fmt.Errorf("unable to download %v: URL has no file name", v)
			}

			// Check if we've already downloaded the file. On a single node,
			// iomHelper succeeds whether or not the file exists.
			v2, err := iomHelper(dst, "")
			if err == nil {
				if _, err = os.Stat(v2); err == nil {
					return v2, nil
				}
			}

			if errors.Is(err, iomeshage.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
				log.Info("attempting to download %v", u)

				// Try to download the file, save to files
				if err := wget(v, dst); err != nil {
					return "", err
				}

				return dst, nil
			}

			return "", err
		case "tar":
			log.Debug("tar preprocessor")

			// url.Parse has no opaque part for "tar:/abs/path"
			path := v[len("tar:"):]

			if !filepath.IsAbs(path) {
				// not absolute -- try to fetch via meshage
				v2, err := iomHelper(path, "")
				if err != nil {
					return v, err
				}
				path = v2
			}

			// check to see how many things are in the top-level directory, with
			// the names as they are on disk
			out, err := processWrapper("tar", "--quoting-style=literal", "--exclude=*/*", "-tf", path)
			if err != nil {
				return v, err
			}

			if strings.Count(out, "\n") != 1 || filepath.Clean(strings.TrimSpace(out)) == "." {
				return v, errors.New("unable to handle tar without a single top-level directory")
			}

			// remove trailing "\n"
			out = out[:len(out)-1]

			// the line can be a warning of tar, which can have a path in it
			if name := strings.TrimRight(out, "/"); name != filepath.Base(name) || name == ".." {
				return v, errors.New("unable to handle tar without a single top-level directory")
			}

			// check to see if we already extracted this tar
			dst := filepath.Join(filepath.Dir(path), out)
			if _, err := os.Stat(dst); err == nil {
				return dst, nil
			}

			log.Debug("untar to %v", dst)

			// extract to a temporary directory so a failure never leaves a partial dst
			tmp, err := os.MkdirTemp(filepath.Dir(path), ".untar_")
			if err != nil {
				return v, err
			}
			defer os.RemoveAll(tmp)

			// do the extraction
			_, err = processWrapper("tar", "-C", tmp, "-xf", path)
			if err != nil {
				return v, err
			}

			fi, err := os.Lstat(filepath.Join(tmp, out))
			if err != nil {
				return v, err
			}
			if !fi.IsDir() && !fi.Mode().IsRegular() {
				return v, fmt.Errorf("unable to use tar %v: its top-level member %q is %v, want a folder or a regular file", path, fi.Name(), specialFileType(fi.Mode()))
			}

			if err := renameOrReuse(filepath.Join(tmp, out), dst); err != nil {
				return v, err
			}

			return dst, nil
		}
	}

	return v, nil
}

// cliPreprocessor allows modifying commands post-compile but pre-process.
// Current preprocessors are: "file:", "http://", and "https://".
func cliPreprocessor(c *minicli.Command) error {
	for k, v := range c.StringArgs {

		v2, err := cliPreprocess(v)
		if err != nil {
			log.Debug("cliPreprocessor: StringArg[%s] preprocess error: %v", k, err)
			return err
		}

		if v != v2 {
			log.Info("cliPreprocess: [%v] %v -> %v", k, v, v2)
		}
		c.StringArgs[k] = v2
	}

	for k := range c.ListArgs {
		for k2, v := range c.ListArgs[k] {
			// Disk specs may contain an iomeshage-backed path followed by
			// interface/cache options, e.g.:
			//   file:foo.qcow2,virtio,writeback
			// Generic preprocessing would incorrectly treat the entire string as
			// the file path. Let ParseDiskConfig handle preprocessing of only the
			// path portion.
			if k == "diskspec" {
				log.Debug("cliPreprocessor: skipping preprocessing for ListArg[%s][%d]", k, k2)
				continue
			}
			v2, err := cliPreprocess(v)
			if err != nil {
				return err
			}

			if v != v2 {
				log.Info("cliPreprocessor: [%v][%v] %v -> %v", k, k2, v, v2)
			}
			c.ListArgs[k][k2] = v2
		}
	}

	return nil
}
