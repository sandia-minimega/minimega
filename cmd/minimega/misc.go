// Copyright 2012-2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"

	_ "github.com/jbuchbinder/gopnm"
	"github.com/nfnt/resize"
)

type errSlice []error

// makeErrSlice turns a slice of errors into an errSlice which implements the
// Error interface. This checks to make sure that there is at least one non-nil
// error in the slice and returns nil otherwise.
func makeErrSlice(errs []error) error {
	var found bool

	for _, err := range errs {
		if err != nil {
			found = true
			break
		}
	}

	if !found {
		return nil
	}

	return errSlice(errs)
}

func (errs errSlice) Error() string {
	return errs.String()
}

func (errs errSlice) String() string {
	vals := []string{}
	for _, err := range errs {
		if err != nil {
			vals = append(vals, err.Error())
		}
	}
	return strings.Join(vals, "\n")
}

// unreachable returns an error when we reach a condition that should be
// unreachable and tags the file/line number. This usually means our CLI
// handling is wrong (i.e. we missed a case).
func unreachable() error {
	_, file, line, _ := runtime.Caller(1)

	return fmt.Errorf("unreachable %v:%v, please report.", file, line)
}

func generateUUID() string {
	uuid, err := os.ReadFile("/proc/sys/kernel/random/uuid")
	if err != nil {
		log.Error("generateUUID: %v", err)
		return "00000000-0000-0000-0000-000000000000"
	}
	uuid = uuid[:len(uuid)-1]
	log.Debug("generated UUID: %v", string(uuid))
	return string(uuid)
}

// randomMACAttempts bounds randomMac's retries; a usable address is rejected
// far less than once in a million draws, so running out means a logic error.
const randomMACAttempts = 100

// generate a random mac address and return as a string
func randomMac() (string, error) {
	if len(validMACPrefix) == 0 {
		return "", errors.New("no usable MAC prefixes")
	}

	r := rand.New(rand.NewSource(time.Now().UnixNano()))

	for range randomMACAttempts {
		prefix := validMACPrefix[r.Intn(len(validMACPrefix))]
		hw := [6]byte{prefix[0], prefix[1], prefix[2], byte(r.Intn(256)), byte(r.Intn(256)), byte(r.Intn(256))}

		if isUsableRandomMAC(hw) {
			mac := net.HardwareAddr(hw[:]).String()
			log.Debug("generated mac: %v", mac)
			return mac, nil
		}
	}

	return "", fmt.Errorf("no usable MAC generated in %v attempts", randomMACAttempts)
}

var errOpenQuote = errors.New("a double quote has no end")

// Return a slice of strings, split on whitespace, not unlike strings.Fields(),
// except that quoted fields are grouped.
//
//	Example: a b "c d" e="f g"
//	will return: ["a", "b", "c d", "e=f g"]
func fieldsQuoteEscape(input string) ([]string, error) {
	log.Debug("fieldsQuoteEscape splitting: %q", input)
	var ret []string
	var field strings.Builder
	var inField, open bool

	flush := func() {
		if inField {
			ret = append(ret, field.String())
			field.Reset()
			inField = false
		}
	}

	for len(input) > 0 {
		r, n := utf8.DecodeRuneInString(input)
		if !open && unicode.IsSpace(r) {
			flush()
		} else {
			inField = true
			if r == '"' {
				open = !open
			} else {
				field.WriteString(input[:n])
			}
		}
		input = input[n:]
	}
	if open {
		return nil, errOpenQuote
	}
	flush()
	log.Debug("generated: %#v", ret)
	return ret, nil
}

// splitArgs splits a line of arguments that quoteArg wrote. It unquotes an
// argument only if quoteArg would have quoted it, because an older version
// wrote arguments such as `"a"` and `it's` as they are.
func splitArgs(line string) []string {
	var res []string

	for line = strings.TrimSpace(line); line != ""; line = strings.TrimSpace(line) {
		n := strings.IndexFunc(line, unicode.IsSpace)
		if n < 0 {
			n = len(line)
		}
		arg := line[:n]

		if line[0] == '"' {
			q, _ := strconv.QuotedPrefix(line)
			v, err := strconv.Unquote(q)
			rest := line[len(q):]
			if err == nil && quoteArg(v) != v && (rest == "" || strings.IndexFunc(rest, unicode.IsSpace) == 0) {
				arg, n = v, len(q)
			}
		}

		res = append(res, arg)
		line = line[n:]
	}

	return res
}

func unescapeString(input []string) string {
	var ret string
	for _, v := range input {
		containsWhite := false
		for _, x := range v {
			if unicode.IsSpace(x) {
				containsWhite = true
				break
			}
		}
		if containsWhite {
			ret += fmt.Sprintf(" \"%v\"", v)
		} else {
			ret += fmt.Sprintf(" %v", v)
		}
	}
	log.Debug("unescapeString generated: %v", ret)
	return strings.TrimSpace(ret)
}

// quoteJoin joins the shell arguments of a command, quoting those that need it.
// An argument with a quote and no space can be part of a line that the shell
// split, as in "minimega -e $line", and then quoteJoin quotes no #.
func quoteJoin(args []string) string {
	hasSpace := func(arg string) bool { return strings.ContainsFunc(arg, unicode.IsSpace) }
	split := slices.ContainsFunc(args, func(arg string) bool { return !hasSpace(arg) && strings.ContainsAny(arg, `"'`) })

	res := make([]string, len(args))
	for i, arg := range args {
		comment := arg == minicli.CommentLeader || i == 0 && strings.HasPrefix(arg, minicli.CommentLeader)
		if arg == "" || hasSpace(arg) || strings.Contains(arg, minicli.CommentLeader) && !split && !comment {
			arg = quoteArg(arg)
		}
		res[i] = arg
	}

	return strings.Join(res, " ")
}

// converts a byte count to a human-readable string in IEC format
func humanReadableBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB",
		float64(b)/float64(div), "KMGTPE"[exp])
}

// convert a src ppm image to a dst png image, resizing to a largest dimension
// max if max != 0
func ppmToPng(src []byte, max int) ([]byte, error) {
	in := bytes.NewReader(src)

	img, _, err := image.Decode(in)
	if err != nil {
		return nil, err
	}

	// resize the image if necessary
	if max != 0 {
		img = resize.Thumbnail(uint(max), uint(max), img, resize.NearestNeighbor)
	}

	out := new(bytes.Buffer)

	err = png.Encode(out, img)
	if err != nil {
		return nil, err
	}

	return out.Bytes(), nil
}

// hasCommand tests whether the pattern of cmd or of any of its subcommands has
// the given prefix. The typed text can be a short form, such as "rea f.mm".
// This is used to ensure that certain commands don't get nested such as `read`
// and `mesh send`.
func hasCommand(cmd *minicli.Command, prefix string) bool {
	return strings.HasPrefix(cmd.Pattern(), prefix) ||
		(cmd.Subcommand != nil && hasCommand(cmd.Subcommand, prefix))
}

// isReserved checks whether the provided string is a reserved identifier.
func isReserved(s string) bool {
	for _, r := range reserved {
		if r == s {
			return true
		}
	}

	return false
}

// hasWildcard tests whether the lookup table has Wildcard set. If it does, and
// there are more keys set than just the Wildcard, it logs a message.
func hasWildcard(v map[string]bool) bool {
	if v[Wildcard] && len(v) > 1 {
		log.Info("found wildcard amongst names, making command wild")
	}

	return v[Wildcard]
}

// saveFile writes data to the provided file. On error, it logs the error and
// leaves an existing file unchanged.
func saveFile(fpath, data string) {
	log.Debug("writing to %v", fpath)

	if err := replaceFile(fpath, data); err != nil {
		log.Error("write %v failed: %v", fpath, err)
	}
}

// replaceFile writes data to a new file in the same directory and renames it to
// fpath. The new file gets the mode of the old one.
func replaceFile(fpath, data string) error {
	// see wget for the reason to not use os.CreateTemp
	tmp := filepath.Join(filepath.Dir(fpath), fmt.Sprintf(".%v-%x", filepath.Base(fpath), rand.Uint64()))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0664)
	if err != nil {
		return err
	}
	defer os.Remove(tmp) // no-op after a successful rename

	if fi, err2 := os.Stat(fpath); err2 == nil {
		err = f.Chmod(fi.Mode().Perm())
	}
	if err == nil {
		_, err = f.WriteString(data)
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}

	return os.Rename(tmp, fpath)
}

// stateMu serializes the writes of the vlans, taps, and bridges files. While
// holding it, take only the locks that the contents of these files need.
var stateMu sync.Mutex

// writeState writes the result of info to the file name in the base directory.
// It calls info with stateMu held, so the last write has the newest state.
func writeState(name string, info func() string) {
	stateMu.Lock()
	defer stateMu.Unlock()

	saveFile(filepath.Join(*f_base, name), info())
}

// marshal returns the JSON-marshaled version of `v`. If we are unable to
// marshal it for whatever reason, we log an error and return an empty string.
func marshal(v interface{}) string {
	if v == nil {
		return ""
	}

	b, err := json.Marshal(v)
	if err != nil {
		log.Error("unable to marshal %v: %v", v, err)
		return ""
	}

	return string(b)
}

func checkPath(v string) string {
	if v == "" {
		return ""
	}

	// Ensure that relative paths are always relative to /files/
	if !filepath.IsAbs(v) {
		v = filepath.Join(*f_iomBase, v)
	}

	if _, err := os.Stat(v); os.IsNotExist(err) {
		log.Warn("file does not exist: %v", v)
	}

	return v
}

// errEmptyVLAN is the error for an interface with no VLAN.
var errEmptyVLAN = errors.New("VLAN must be non-empty string")

// parseVLAN turns a string into a VLAN. Unlike lookupVLAN, it returns
// vlans.ErrUnallocated for an alias that does not exist.
func parseVLAN(namespace, alias string) (int, error) {
	if alias == "" {
		return 0, errEmptyVLAN
	}

	return vlans.ParseVLAN(namespace, alias)
}

// lookupVLAN uses the vlans and active namespace to turn a string into a VLAN.
// If the VLAN didn't already exist, broadcasts the update to the cluster.
func lookupVLAN(namespace, alias string) (int, error) {
	vlan, err := parseVLAN(namespace, alias)
	if err != vlans.ErrUnallocated {
		// nil or other error
		return vlan, err
	}

	vlan, created, err := vlans.Allocate(namespace, alias)
	if err != nil {
		return 0, err
	}

	if created {
		// update file so that we have a copy of the vlans if minimega crashes
		writeState("vlans", vlanInfo)

		broadcastVLANAlias(namespace, alias, vlan)
	}

	return vlan, nil
}

// broadcastVLANAlias sends an alias update to all mesh nodes. The source
// marker prevents recipients from broadcasting the update again.
func broadcastVLANAlias(namespace, alias string, vlan int) {
	cmd := minicli.MustCompilef("namespace %v vlans add %v %v", namespace, quoteArg(alias), vlan)
	cmd.SetRecord(false)
	cmd.SetSource(namespace)

	respChan, err := meshageSend(cmd, Wildcard)
	if err != nil {
		// Alias updates are best-effort; the local mapping remains valid.
		log.Error("unable to broadcast alias update: %v", err)
		return
	}

	// Read all the responses, looking for errors.
	go func() {
		for resps := range respChan {
			for _, resp := range resps {
				if resp.Error != "" {
					log.Error("unable to send alias %v -> %v to %v: %v", alias, vlan, resp.Host, resp.Error)
				}
			}
		}
	}()
}

func recoverVLANs() error {
	f, err := os.Open(filepath.Join(*f_base, "vlans"))
	if err == nil {
		defer f.Close()

		var (
			scanner = bufio.NewScanner(f)
			skip    = true
			lost    []int // the VLANs of the skipped rows
		)

		for scanner.Scan() {
			if skip {
				// skip first line in file (header data)
				skip = false
				continue
			}

			if err := recoverVLAN(scanner.Text()); err != nil {
				log.Error("skipping row %q of the vlans file: %v", scanner.Text(), err)

				if f := strings.Fields(scanner.Text()); len(f) > 0 {
					if vlan, err := strconv.Atoi(f[len(f)-1]); err == nil {
						lost = append(lost, vlan)
					}
				}
			}
		}

		if err := scanner.Err(); err != nil {
			return fmt.Errorf("unable to process vlans file: %w", err)
		}

		// a VM can still use such a VLAN; a later row can have an alias for it
		for _, vlan := range lost {
			if _, err := vlans.GetAlias(vlan); err == vlans.ErrUnallocated && vlans.Blacklist(vlan) == nil {
				log.Warn("blacklisting VLAN %v from a skipped row of the vlans file", vlan)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("unable to open vlans file: %w", err)
	}

	return nil
}

// recoverVLAN adds the alias of one row of the vlans file.
func recoverVLAN(row string) error {
	// an alias can have spaces, so the ID is the text after the last one
	row = strings.Trim(row, " \t")

	i := strings.LastIndexAny(row, " \t")
	if i < 0 {
		return fmt.Errorf("expected exactly two columns in vlans file: got %d", len(strings.Fields(row)))
	}

	alias, id := strings.TrimRight(row[:i], " \t"), row[i+1:]
	if strings.HasPrefix(alias, `"`) {
		// an alias from an older version is unquoted, and starts with its namespace
		if args := splitArgs(alias); len(args) == 1 {
			alias = args[0]
		}
	}

	vlan, err := strconv.Atoi(id)
	if err != nil {
		return fmt.Errorf("invalid VLAN ID %s for alias %s provided in vlans file: %w", id, alias, err)
	}

	if err := vlans.AddAlias("", alias, vlan); err != nil {
		return fmt.Errorf("unable to add VLAN alias %s (ID %d): %w", alias, vlan, err)
	}

	return nil
}

// printVLAN uses the vlans and active namespace to print a vlan.
func printVLAN(namespace string, vlan int) string {
	return vlans.PrintVLAN(namespace, vlan)
}

// cellEscaper escapes the characters that tabwriter reads as the end of a cell
// and that quoteArg keeps.
var cellEscaper = strings.NewReplacer("\v", `\v`, "\f", `\f`)

// quoteCell quotes an argument for a row of the vlans file. splitArgs reads it.
func quoteCell(s string) string {
	return cellEscaper.Replace(quoteArg(s))
}

// vlanInfo returns formatted information about all the vlans.
func vlanInfo() string {
	info := vlans.Tabular("")
	if len(info) == 0 {
		return ""
	}

	var o bytes.Buffer
	w := new(tabwriter.Writer)
	w.Init(&o, 5, 0, 1, ' ', 0)
	fmt.Fprintf(w, "Alias\tVLAN\n")
	for _, i := range info {
		fmt.Fprintf(w, "%v\t%v\n", quoteCell(i[0]), i[1])
	}

	w.Flush()
	return o.String()
}

// wget downloads a URL and writes it to disk, creates parent directories if
// needed.
func wget(u, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}

	resp, err := http.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unable to download %v: %v", u, resp.Status)
	}

	// download to a temp file so a failed or partial download is never
	// mistaken for a cached file. Not os.CreateTemp: its 0600 would survive
	// the rename, where os.Create gives 0666 minus the umask.
	tmp := filepath.Join(filepath.Dir(dst), fmt.Sprintf(".wget-%x", rand.Uint64()))
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
	if err != nil {
		return err
	}
	defer os.Remove(out.Name()) // no-op after a successful rename

	if _, err := io.Copy(out, resp.Body); err != nil {
		out.Close()
		return err
	}

	if err := out.Close(); err != nil {
		return err
	}

	return os.Rename(out.Name(), dst)
}

func writeInt(filename string, value int) error {
	log.Debug("writing %v to %v", value, filename)

	b := []byte(strconv.Itoa(value))
	return os.WriteFile(filename, b, 0644)
}

func readInt(filename string) (int, error) {
	b, err := os.ReadFile(filename)
	if err != nil {
		return 0, fmt.Errorf("unable to read %v: %v", filename, err)
	}

	s := strings.TrimSpace(string(b))

	run, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("expected int from %v, not `%v`", filename, s)
	}

	log.Debug("got %v from %v", int(run), filename)

	return int(run), nil
}

func mesh(vals []string, pairwise bool) map[string][]string {
	res := make(map[string][]string)

	if pairwise {
		for _, v := range vals {
			for _, v2 := range vals {
				if v == v2 {
					continue
				}

				res[v] = append(res[v], v2)
			}
		}

		return res
	}

	n := uint(math.Ceil(math.Log2(float64(len(vals)))))
	log.Info("generating mesh with %v links per endpoint", n)

	for i, v := range vals {
		for j := uint(0); j < n; j++ {
			i2 := (i + 1<<j) % len(vals)
			res[v] = append(res[v], vals[i2])
		}
	}

	return res
}
