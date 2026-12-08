// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

// Package harness is the shared support code for the live integration tests
// in the sibling group directories (core, ...): the command socket client,
// polling and cc helpers, and parsers for the artifacts minimega writes. It
// has no build tag, so its own unit tests run without a deployment. See
// tests/live/README.md.
package harness

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

// Environment knobs. Defaults match tests/live/run.sh and the Docker
// deployment described in docker/README.md.
var (
	// minimega -base directory holding the command socket (bind-mounted
	// from the container).
	mmBase = envOr("LIVE_MM_BASE", "/tmp/minimega")
	// minimega -filepath directory (bind-mounted from the container).
	MMFiles = envOr("LIVE_MM_FILES", filepath.Join(mmBase, "files"))
	// namespace created by topology.mm
	Namespace = envOr("LIVE_NAMESPACE", "live")
	// Docker container running minimega; used for host-side assertions
	// (Open vSwitch, host taps, processes). Empty disables those checks.
	container = envOr("LIVE_CONTAINER", "minimega")
	// URL where miniweb is reachable from the test host.
	MiniwebURL = envOr("LIVE_MINIWEB_URL", "http://127.0.0.1:9001")
	// directory for artifacts worth keeping (screenshots, pcaps)
	artifactDir = envOr("LIVE_ARTIFACTS", filepath.Join(os.TempDir(), "minimega-live-artifacts"))
	// how long to wait for the topology to settle (boot, DHCP, OSPF)
	SettleTimeout = envDuration("LIVE_SETTLE_TIMEOUT", 6*time.Minute)
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// mm is a thin wrapper around miniclient that runs commands in the test
// namespace and turns responses into errors and tables.
type mm struct {
	conn *miniclient.Conn
}

var client *mm

// Connect dials the minimega command socket. Call it once, from TestMain,
// before any other function in this package.
func Connect() error {
	c, err := dial()
	client = c
	return err
}

// Run runs a command in the test namespace.
func Run(cmd string) (minicli.Responses, error) { return client.run(cmd) }

// Text runs a command in the test namespace and returns the concatenated
// simple responses.
func Text(cmd string) (string, error) { return client.text(cmd) }

// Raw runs a command exactly as given, outside the test namespace.
func Raw(cmd string) (minicli.Responses, error) { return client.raw(cmd) }

func dial() (*mm, error) {
	conn, err := miniclient.Dial(mmBase)
	if err != nil {
		return nil, fmt.Errorf("dial minimega at %v: %w", mmBase, err)
	}
	return &mm{conn: conn}, nil
}

// raw runs a command exactly as given and returns every response from every
// host. Command errors are joined into the returned error.
func (m *mm) raw(cmd string) (minicli.Responses, error) {
	var out minicli.Responses
	var errs []string

	for r := range m.conn.Run(cmd) {
		if r.Status {
			continue
		}
		for _, resp := range r.Resp {
			if resp.Error != "" {
				errs = append(errs, fmt.Sprintf("%v: %v", resp.Host, resp.Error))
			}
			out = append(out, resp)
		}
	}

	if err := m.conn.Error(); err != nil {
		// the socket broke; reconnect so later subtests still get a chance
		if c, derr := dial(); derr == nil {
			m.conn = c.conn
		}
		return out, fmt.Errorf("%q: connection error: %w", cmd, err)
	}

	if len(errs) > 0 {
		return out, fmt.Errorf("%q: %v", cmd, strings.Join(errs, "; "))
	}

	return out, nil
}

// run runs a command in the test namespace.
func (m *mm) run(cmd string) (minicli.Responses, error) {
	return m.raw(fmt.Sprintf("namespace %v %v", Namespace, cmd))
}

// text runs a command and returns the concatenated simple responses.
func (m *mm) text(cmd string) (string, error) {
	resps, err := m.run(cmd)
	var b strings.Builder
	for _, r := range resps {
		b.WriteString(r.Response)
	}
	return b.String(), err
}

// Row is one tabular row keyed by column header. The responding host is
// stored under "host".
type Row map[string]string

// table runs a command and flattens tabular responses from all hosts.
func (m *mm) table(cmd string) ([]Row, error) {
	resps, err := m.run(cmd)
	return ToRows(resps), err
}

func ToRows(resps minicli.Responses) []Row {
	var rows []Row
	for _, r := range resps {
		for _, t := range r.Tabular {
			rw := Row{"host": r.Host}
			for i, h := range r.Header {
				if i < len(t) {
					rw[h] = t[i]
				}
			}
			rows = append(rows, rw)
		}
	}
	return rows
}

// must* helpers fail the current test on error.

func MustRun(t testing.TB, cmd string) minicli.Responses {
	t.Helper()
	resps, err := client.run(cmd)
	if err != nil {
		t.Fatalf("command failed: %v", err)
	}
	return resps
}

func MustText(t testing.TB, cmd string) string {
	t.Helper()
	s, err := client.text(cmd)
	if err != nil {
		t.Fatalf("command failed: %v", err)
	}
	return s
}

func MustTable(t testing.TB, cmd string) []Row {
	t.Helper()
	rows, err := client.table(cmd)
	if err != nil {
		t.Fatalf("command failed: %v", err)
	}
	return rows
}

// VMInfo returns "vm info" rows keyed by VM name.
func VMInfo(t testing.TB) map[string]Row {
	t.Helper()
	vms := map[string]Row{}
	for _, r := range MustTable(t, "vm info") {
		vms[r["name"]] = r
	}
	return vms
}

// Eventually retries fn until it succeeds or the timeout expires.
func Eventually(t testing.TB, timeout, interval time.Duration, fn func() error) {
	t.Helper()
	if err := poll(timeout, interval, fn); err != nil {
		t.Fatalf("condition not met after %v: %v", timeout, err)
	}
}

func poll(timeout, interval time.Duration, fn func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(interval)
	}
}

// List parses minimega's "[a, b]" list formatting.
func List(s string) []string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if s == "" {
		return nil
	}
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// --- command and control ---------------------------------------------------

var ccSeq atomic.Int64

// CCRun issues a cc command (e.g. `exec hostname`, `send foo`) filtered to the
// given cc filter and waits until `want` clients have responded. It returns
// per-VM results read from the miniccc_responses directory and the command ID.
func CCRun(t testing.TB, filter, command string, want int, timeout time.Duration) (map[string]CCResult, int) {
	t.Helper()
	res, id, err := ccTry(filter, command, want, timeout)
	if err != nil {
		t.Fatal(err)
	}
	return res, id
}

// ccTry is CCRun without failing the test, so callers can retry.
func ccTry(filter, command string, want int, timeout time.Duration) (map[string]CCResult, int, error) {
	prefix := fmt.Sprintf("live%d", ccSeq.Add(1))
	if err := ccIssue(filter, command, prefix); err != nil {
		return nil, -1, err
	}
	id, err := client.ccWait(func(r Row) bool { return r["prefix"] == prefix }, "prefix "+prefix, command, want, timeout)
	if err != nil {
		return nil, id, err
	}
	res, err := client.ccRead(id)
	return res, id, err
}

// CCWithFilter returns the minimega command that sends the cc command (e.g.
// `exec hostname`) to the clients that match filter, whatever cc filter is
// set. The empty filter matches every client.
func CCWithFilter(filter, command string) string {
	if strings.TrimSpace(filter) == "" {
		filter = "all"
	}
	return fmt.Sprintf("cc with-filter %v %v", minicli.Join([]string{filter}), command)
}

// ccIssue sends a cc command to the clients that match filter, under the
// given prefix. The command names its filter (cc with-filter), so it does not
// read or change the cc filter of the namespace or of a connection.
func ccIssue(filter, command, prefix string) error {
	_, err := client.run("cc prefix " + prefix)
	if err == nil {
		_, err = client.run(CCWithFilter(filter, command))
	}
	// always reset the shared cc prefix before checking the error
	client.run("clear cc prefix")
	if err != nil {
		return fmt.Errorf("cc %v: %w", command, err)
	}
	return nil
}

// ccWait waits until the cc command that match selects has want responses
// and returns its ID (-1 if it never appeared). what names the command in
// errors.
func (m *mm) ccWait(match func(Row) bool, what, command string, want int, timeout time.Duration) (int, error) {
	id := -1
	err := poll(timeout, 250*time.Millisecond, func() error {
		rows, err := m.table("cc commands")
		if err != nil {
			return err
		}
		for _, r := range rows {
			if !match(r) {
				continue
			}
			id, _ = strconv.Atoi(r["id"])
			if n, _ := strconv.Atoi(r["responses"]); n < want {
				return fmt.Errorf("cc command %v (%v): %d/%d responses", id, command, n, want)
			}
			return nil
		}
		return fmt.Errorf("cc command with %v not found", what)
	})
	if err != nil {
		return id, fmt.Errorf("after %v: %w", timeout, err)
	}
	return id, nil
}

// CCWait waits until the cc command with the given ID has want responses and
// returns the per-VM results. Use it for commands that something other than
// this package posted.
func CCWait(t testing.TB, id, want int, timeout time.Duration) map[string]CCResult {
	t.Helper()
	res, err := client.ccWaitID(id, want, timeout)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (m *mm) ccWaitID(id, want int, timeout time.Duration) (map[string]CCResult, error) {
	sid := strconv.Itoa(id)
	if _, err := m.ccWait(func(r Row) bool { return r["id"] == sid }, "ID "+sid, "ID "+sid, want, timeout); err != nil {
		return nil, err
	}
	return m.ccRead(id)
}

// CCResults reads the responses that the cc command with the given ID has so
// far, keyed by VM name.
func CCResults(t testing.TB, id int) map[string]CCResult {
	t.Helper()
	res, err := client.ccRead(id)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// CCCommandFilter returns the filter that `cc commands` shows for the command
// with the given ID, with its terms sorted (e.g. "name=host-a1 && role=server").
// The filter that matches every client is "".
func CCCommandFilter(t testing.TB, id int) string {
	t.Helper()
	sid := strconv.Itoa(id)
	for _, r := range MustTable(t, "cc commands") {
		if r["id"] == sid {
			return sortFilter(r["filter"])
		}
	}
	t.Fatalf("cc command %v not found", id)
	return ""
}

// sortFilter sorts the terms of a filter as `cc commands` shows it: minimega
// lists the tags of a filter in no fixed order.
func sortFilter(s string) string {
	terms := strings.Split(s, " && ")
	sort.Strings(terms)
	return strings.Join(terms, " && ")
}

// commandID returns the ID that minimega gave the cc command it posted for
// resps.
func commandID(resps minicli.Responses) (int, error) {
	for _, r := range resps {
		switch v := r.Data.(type) {
		case float64:
			if v == float64(int(v)) {
				return int(v), nil
			}
		case int:
			return v, nil
		}
	}
	return -1, fmt.Errorf("no cc command ID in the response")
}

// Conn is one more connection to the minimega command socket. minimega keeps
// a cc filter for each connection and namespace, so a test that sets one (`cc
// filter`) uses a Conn of its own. Commands run in the test namespace.
type Conn struct {
	m *mm
}

// NewConn dials the minimega command socket. The connection is closed when
// the test ends.
func NewConn(t testing.TB) *Conn {
	t.Helper()
	m, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	c := &Conn{m: m}
	t.Cleanup(c.Close)
	return c
}

// Close closes the connection. minimega then forgets its cc filter.
func (c *Conn) Close() { c.m.conn.Close() }

// Run runs a command in the test namespace on this connection.
func (c *Conn) Run(cmd string) (minicli.Responses, error) { return c.m.run(cmd) }

// MustRun runs a command on this connection and fails the test on error.
func (c *Conn) MustRun(t testing.TB, cmd string) minicli.Responses {
	t.Helper()
	resps, err := c.m.run(cmd)
	if err != nil {
		t.Fatal(err)
	}
	return resps
}

// MustTable runs a command on this connection and returns its rows.
func (c *Conn) MustTable(t testing.TB, cmd string) []Row {
	t.Helper()
	rows, err := c.m.table(cmd)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// CC posts a cc command (e.g. `exec hostname`) on this connection as given,
// so that it uses the cc filter of the connection, and waits until `want`
// clients have responded. It returns the per-VM results and the command ID.
func (c *Conn) CC(t testing.TB, command string, want int, timeout time.Duration) (map[string]CCResult, int) {
	t.Helper()
	res, id, err := c.CCTry(command, want, timeout)
	if err != nil {
		t.Fatal(err)
	}
	return res, id
}

// CCTry is CC without failing the test, for use from other goroutines.
func (c *Conn) CCTry(command string, want int, timeout time.Duration) (map[string]CCResult, int, error) {
	return c.ccPost("cc "+command, want, timeout)
}

// CCCommand is CC for a whole command that posts a cc command, such as
// `ns run cc exec hostname`.
func (c *Conn) CCCommand(t testing.TB, command string, want int, timeout time.Duration) (map[string]CCResult, int) {
	t.Helper()
	res, id, err := c.ccPost(command, want, timeout)
	if err != nil {
		t.Fatal(err)
	}
	return res, id
}

// ccPost runs a command that posts a cc command and waits until `want`
// clients have responded to the posted command.
func (c *Conn) ccPost(command string, want int, timeout time.Duration) (map[string]CCResult, int, error) {
	resps, err := c.m.run(command)
	if err != nil {
		return nil, -1, err
	}
	id, err := commandID(resps)
	if err != nil {
		return nil, -1, fmt.Errorf("%v: %w", command, err)
	}
	res, err := c.m.ccWaitID(id, want, timeout)
	if err != nil {
		return res, id, fmt.Errorf("%v: %w", command, err)
	}
	return res, id, nil
}

// SocketPath returns the path of the minimega command socket, for clients
// other than this package (e.g. the Python binding).
func SocketPath() string { return filepath.Join(mmBase, "minimega") }

// ccRead reads the responses to a cc command, keyed by VM name.
func (m *mm) ccRead(id int) (map[string]CCResult, error) {
	rows, err := m.table("vm info")
	if err != nil {
		return nil, err
	}
	byUUID := map[string]string{}
	for _, r := range rows {
		byUUID[r["uuid"]] = r["name"]
	}
	return readResponses(filepath.Join(MMFiles, Namespace, "miniccc_responses", strconv.Itoa(id)), byUUID)
}

// CCExec runs a shell command on exactly one VM and returns its result.
// minimega expands $name and ${name} in every command it gets, from its own
// environment, so the script cannot use shell variables. $(command) is not
// changed.
func CCExec(t testing.TB, vm, script string) CCResult {
	t.Helper()
	r, err := ccExecTry(vm, script, 90*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// ccExecTry is CCExec without failing the test, so callers can retry.
func ccExecTry(vm, script string, timeout time.Duration) (CCResult, error) {
	res, _, err := ccTry("name="+vm, fmt.Sprintf("exec sh -c %q", script), 1, timeout)
	if err != nil {
		return CCResult{}, err
	}
	return execResult(res, vm)
}

// CCOK runs a shell command on one VM and fails the test unless it exits 0.
func CCOK(t testing.TB, vm, script string) string {
	t.Helper()
	r := CCExec(t, vm, script)
	if r.ExitCode != 0 {
		t.Fatalf("%v: `%v` exited %d\nstdout: %s\nstderr: %s", vm, script, r.ExitCode, r.Stdout, r.Stderr)
	}
	return r.Stdout
}

// CCEventually retries a shell command on one VM until it exits 0. A missing
// response is retried like a failing command, within the same timeout.
func CCEventually(t testing.TB, vm, script string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var out string
	Eventually(t, timeout, time.Second, func() error {
		r, err := ccExecTry(vm, script, max(time.Until(deadline), 5*time.Second))
		if err != nil {
			return err
		}
		if r.ExitCode != 0 {
			return fmt.Errorf("%v: `%v` exited %d: %s%s", vm, script, r.ExitCode, r.Stdout, r.Stderr)
		}
		out = r.Stdout
		return nil
	})
	return out
}

// --- host side ---------------------------------------------------------------

// InContainer runs a command inside the minimega container. Tests that need
// it are skipped when LIVE_CONTAINER is empty.
func InContainer(t testing.TB, args ...string) (string, error) {
	t.Helper()
	if container == "" {
		t.Skip("LIVE_CONTAINER not set")
	}
	var out bytes.Buffer
	cmd := exec.Command("docker", append([]string{"exec", container}, args...)...)
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

// MinimegaCPU returns the CPU time the minimega process has used so far.
func MinimegaCPU(t testing.TB) time.Duration {
	t.Helper()
	// the PID file holds minimega's PID inside the container
	pid, err := os.ReadFile(filepath.Join(mmBase, "minimega.pid"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := InContainer(t, "cat", "/proc/"+strings.TrimSpace(string(pid))+"/stat")
	if err != nil {
		t.Fatalf("reading minimega's CPU time: %v: %v", err, out)
	}
	d, err := ProcCPU(out)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Artifact returns a path for a file worth keeping, creating its directory.
// The second return value is the same path as seen from inside minimega, for
// commands that write files (screenshots, captures).
func Artifact(t testing.TB, name string) (host, mmPath string) {
	t.Helper()
	dir := filepath.Join(MMFiles, Namespace, "artifacts")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	host = filepath.Join(dir, name)
	// MMFiles is bind-mounted at the same path inside the container
	mmPath = host
	return host, mmPath
}

// Keep copies a file into the artifact directory uploaded by CI.
func Keep(t testing.TB, src string) {
	t.Helper()
	if err := os.MkdirAll(artifactDir, 0755); err != nil {
		t.Logf("artifact dir: %v", err)
		return
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Logf("keep %v: %v", src, err)
		return
	}
	dst := filepath.Join(artifactDir, filepath.Base(src))
	if err := os.WriteFile(dst, b, 0644); err != nil {
		t.Logf("keep %v: %v", src, err)
	}
}
