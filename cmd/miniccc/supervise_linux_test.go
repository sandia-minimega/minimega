// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// fastRestarts makes the restart waits short for one test.
func fastRestarts(t *testing.T, wait time.Duration) {
	oldMin, oldMax := minRestartWait, maxRestartWait
	minRestartWait, maxRestartWait = wait, 2*wait
	t.Cleanup(func() { minRestartWait, maxRestartWait = oldMin, oldMax })
}

// superviseInBackground runs supervise and returns a channel that closes when
// it returns.
func superviseInBackground(start func(int) *exec.Cmd, stop <-chan os.Signal) <-chan struct{} {
	returned := make(chan struct{})
	go func() {
		supervise(start, stop)
		close(returned)
	}()
	return returned
}

func waitReturn(t *testing.T, returned <-chan struct{}) {
	t.Helper()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("supervise did not return")
	}
}

func TestNextRestartWait(t *testing.T) {
	cases := []struct {
		prev, ran, want time.Duration
	}{
		{0, 0, minRestartWait},
		{0, stableRun, minRestartWait},
		{time.Second, time.Second, 2 * time.Second},
		{8 * time.Second, stableRun - time.Nanosecond, 16 * time.Second},
		{8 * time.Second, stableRun, minRestartWait},
		{32 * time.Second, time.Second, maxRestartWait},
		{maxRestartWait, time.Second, maxRestartWait},
	}

	for _, c := range cases {
		if got := nextRestartWait(c.prev, c.ran); got != c.want {
			t.Errorf("nextRestartWait(%v, %v) = %v, want %v", c.prev, c.ran, got, c.want)
		}
	}
}

// notSupervised makes the test start as a miniccc without supervisor.
func notSupervised(t *testing.T) {
	t.Helper()

	reset := func() { supervised, agentRestarts = false, "" }
	reset()
	t.Cleanup(reset)
}

// hasRestartsEnv reports whether env has the restart count with value want.
func hasRestartsEnv(env []string, want string) bool {
	for _, v := range env {
		if v == restartsEnv+"="+want {
			return true
		}
	}
	return false
}

func TestSupervisedAgent(t *testing.T) {
	notSupervised(t)
	client.Tags = map[string]string{}
	defer func() { client.Tags = nil }()

	os.Unsetenv(restartsEnv)
	tagRestarts()
	if supervisedAgent() {
		t.Fatal("agent without a supervisor reports that it is supervised")
	}
	if len(client.Tags) != 0 {
		t.Fatalf("tags = %v, want none", client.Tags)
	}
	if hasRestartsEnv(agentEnviron(), "") {
		t.Fatal("environment for a self-update has a restart count without a supervisor")
	}

	t.Setenv(restartsEnv, "3")
	if !supervisedAgent() {
		t.Fatal("agent with a supervisor reports that it is not supervised")
	}
	tagRestarts()
	if got := client.Tags["miniccc_restarts"]; got != "3" {
		t.Fatalf("miniccc_restarts tag = %q, want 3", got)
	}

	// The commands of the agent get its environment, so the count must not
	// stay there. A self-update needs it again.
	if v, ok := os.LookupEnv(restartsEnv); ok {
		t.Fatalf("%v=%v is still in the environment of the agent", restartsEnv, v)
	}
	if !supervisedAgent() {
		t.Fatal("second call reports that the agent is not supervised")
	}
	if !hasRestartsEnv(agentEnviron(), "3") {
		t.Fatal("environment for a self-update does not have the restart count")
	}
}

func TestAgentCommand(t *testing.T) {
	cmd := agentCommand("/usr/local/bin/miniccc")(3)

	if cmd.Path != "/usr/local/bin/miniccc" {
		t.Errorf("path = %v", cmd.Path)
	}
	if !reflect.DeepEqual(cmd.Args[1:], os.Args[1:]) {
		t.Errorf("args = %v, want %v", cmd.Args[1:], os.Args[1:])
	}
	if got := cmd.Env[len(cmd.Env)-1]; got != restartsEnv+"=3" {
		t.Errorf("last env = %v", got)
	}
	if len(cmd.Env) != len(os.Environ())+1 {
		t.Errorf("env has %v entries, want the %v of this process plus one", len(cmd.Env), len(os.Environ()))
	}
	if cmd.Stdin != os.Stdin || cmd.Stdout != os.Stdout || cmd.Stderr != os.Stderr {
		t.Error("agent does not share stdin, stdout and stderr")
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Pdeathsig != syscall.SIGTERM {
		t.Error("agent does not get SIGTERM when the supervisor dies")
	}
}

func TestSuperviseRestartsAgent(t *testing.T) {
	fastRestarts(t, time.Millisecond)

	stop := make(chan os.Signal, 1)
	var got []int
	start := func(restarts int) *exec.Cmd {
		got = append(got, restarts)
		if restarts == 2 {
			stop <- syscall.SIGTERM
		}
		return exec.Command("false")
	}

	waitReturn(t, superviseInBackground(start, stop))

	if want := []int{0, 1, 2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("restart counts = %v, want %v", got, want)
	}
}

func TestSuperviseLogsExitStatus(t *testing.T) {
	fastRestarts(t, time.Millisecond)

	var out bytes.Buffer
	// the default log level, which hides warnings
	log.AddLogger("supervise-test", &out, log.ERROR, false)
	defer log.DelLogger("supervise-test")

	stop := make(chan os.Signal, 1)
	start := func(restarts int) *exec.Cmd {
		if restarts == 1 {
			stop <- syscall.SIGTERM
		}
		return exec.Command("false")
	}

	waitReturn(t, superviseInBackground(start, stop))

	if !strings.Contains(out.String(), "miniccc agent stopped (exit status 1), restart 1 in 1ms") {
		t.Fatalf("log = %q, want the exit status of the agent", out.String())
	}
}

// An exit with status 0 or a death by SIGTERM or SIGINT is a request to stop,
// as with Restart=on-failure of systemd. Other ends make the supervisor start
// the agent again.
func TestSuperviseRestartPolicy(t *testing.T) {
	cases := []struct {
		name    string
		script  string
		restart bool
	}{
		{"exit 0", "exit 0", false},
		{"SIGTERM", "kill -TERM $$", false},
		{"SIGINT", "kill -INT $$", false},
		{"exit 1", "exit 1", true},
		{"SIGKILL", "kill -KILL $$", true},
		{"SIGHUP", "kill -HUP $$", true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fastRestarts(t, time.Millisecond)

			stop := make(chan os.Signal, 1)
			starts := 0
			start := func(restarts int) *exec.Cmd {
				starts++
				if restarts == 1 {
					stop <- syscall.SIGTERM
				}
				return exec.Command("sh", "-c", c.script)
			}

			var out bytes.Buffer
			log.AddLogger("policy-test", &out, log.ERROR, false)
			defer log.DelLogger("policy-test")

			waitReturn(t, superviseInBackground(start, stop))

			if c.restart && starts != 2 {
				t.Fatalf("starts = %v, want 2", starts)
			}
			if !c.restart {
				if starts != 1 {
					t.Fatalf("starts = %v, want 1", starts)
				}
				if !strings.Contains(out.String(), "stop requested") {
					t.Fatalf("log = %q, want the stop request", out.String())
				}
			}
		})
	}
}

func TestSuperviseRetriesFailedStart(t *testing.T) {
	fastRestarts(t, time.Millisecond)

	stop := make(chan os.Signal, 1)
	starts := 0
	start := func(restarts int) *exec.Cmd {
		starts++
		if restarts == 1 {
			stop <- syscall.SIGTERM
		}
		return exec.Command(filepath.Join(t.TempDir(), "missing"))
	}

	waitReturn(t, superviseInBackground(start, stop))

	if starts != 2 {
		t.Fatalf("starts = %v, want 2", starts)
	}
}

func TestSuperviseStopsAgent(t *testing.T) {
	stop := make(chan os.Signal, 1)
	var cmds []*exec.Cmd
	start := func(int) *exec.Cmd {
		cmd := exec.Command("sleep", "60")
		cmds = append(cmds, cmd)
		return cmd
	}

	returned := superviseInBackground(start, stop)
	time.Sleep(100 * time.Millisecond)
	stop <- syscall.SIGTERM
	waitReturn(t, returned)

	if len(cmds) != 1 {
		t.Fatalf("agent started %v times, want 1", len(cmds))
	}
	ws := cmds[0].ProcessState.Sys().(syscall.WaitStatus)
	if !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Fatalf("agent ended with %v, want SIGTERM", cmds[0].ProcessState)
	}
}

func TestSuperviseStopsDuringWait(t *testing.T) {
	fastRestarts(t, time.Hour)

	stop := make(chan os.Signal, 1)
	exited := make(chan struct{})
	start := func(int) *exec.Cmd {
		close(exited)
		return exec.Command("false")
	}

	returned := superviseInBackground(start, stop)
	<-exited
	time.Sleep(100 * time.Millisecond)
	stop <- syscall.SIGTERM
	waitReturn(t, returned)
}

// buildMiniccc builds the miniccc binary of this package.
func buildMiniccc(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds miniccc")
	}

	exe := filepath.Join(t.TempDir(), "miniccc")
	if out, err := exec.Command("go", "build", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return exe
}

// minicccCommand runs the built miniccc without the MINICCC_RESTARTS of this
// process, so that miniccc starts as a supervisor.
func minicccCommand(exe string, args ...string) *exec.Cmd {
	cmd := exec.Command(exe, args...)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, restartsEnv+"=") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	return cmd
}

// An invalid -family makes each agent exit at once, so the supervisor
// restarts it again and again.
func TestMinicccSupervisesAgent(t *testing.T) {
	exe := buildMiniccc(t)
	dir := t.TempDir()

	cmd := minicccCommand(exe, "-uuid", "test-uuid", "-path", dir, "-family", "invalid")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	restarted := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "exit status 1), restart 2 in 2s") {
				close(restarted)
				break
			}
		}
		for scanner.Scan() {
		}
	}()

	select {
	case <-restarted:
	case <-time.After(20 * time.Second):
		t.Fatal("supervisor did not restart the agent twice")
	}

	pidPath := filepath.Join(dir, "miniccc.pid")
	if pid, err := os.ReadFile(pidPath); err != nil || string(pid) != strconv.Itoa(cmd.Process.Pid) {
		t.Fatalf("miniccc.pid = %q, %v; want the supervisor PID %v", pid, err, cmd.Process.Pid)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("supervisor exit: %v", err)
	}
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Fatalf("miniccc.pid still exists after stop: %v", err)
	}
}

func TestMinicccWithoutSupervisor(t *testing.T) {
	exe := buildMiniccc(t)
	dir := t.TempDir()

	out, err := minicccCommand(exe, "-supervise=false", "-uuid", "test-uuid", "-path", dir, "-family", "invalid").CombinedOutput()
	if code := exitCode(err); code != 1 {
		t.Fatalf("exit code = %v (%v), want 1\n%s", code, err, out)
	}
	if !strings.Contains(string(out), "invalid ron dial network family") {
		t.Fatalf("output does not show the agent error:\n%s", out)
	}
}

// dial retries for about 2 hours when it cannot connect. A SIGTERM must stop
// the agent and the supervisor in that time.
func TestMinicccStopsWhileDialing(t *testing.T) {
	exe := buildMiniccc(t)
	dir := t.TempDir()

	cmd := minicccCommand(exe, "-uuid", "test-uuid", "-path", dir, "-family", "unix", "-parent", filepath.Join(dir, "none.sock"), "-level", "error")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	agentPid := filepath.Join(dir, "miniccc-agent.pid")
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if _, err := os.Stat(agentPid); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("agent did not start")
		}
	}
	// let the agent get to dial
	time.Sleep(time.Second)

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("miniccc did not stop while it dials")
	}
}

// A SIGKILL of the supervisor must not leave an agent that runs alone.
func TestMinicccSupervisorKilled(t *testing.T) {
	exe := buildMiniccc(t)
	dir := t.TempDir()

	cmd := minicccCommand(exe, "-uuid", "test-uuid", "-path", dir, "-family", "unix", "-parent", filepath.Join(dir, "none.sock"), "-level", "fatal")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	var agent int
	for end := time.Now().Add(10 * time.Second); agent == 0; time.Sleep(100 * time.Millisecond) {
		if b, err := os.ReadFile(filepath.Join(dir, "miniccc-agent.pid")); err == nil {
			agent, _ = strconv.Atoi(string(b))
		}
		if time.Now().After(end) {
			t.Fatal("agent did not start")
		}
	}
	defer syscall.Kill(agent, syscall.SIGKILL)

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()

	// the agent is gone, or it is a zombie that waits for its new parent
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(agent) + "/stat")
		if err != nil || strings.HasPrefix(string(stat[bytes.LastIndexByte(stat, ')')+1:]), " Z") {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("agent %v still runs after the supervisor was killed", agent)
		}
	}
}

func exitCode(err error) int {
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode()
	}
	if err == nil {
		return 0
	}
	return -1
}

// tagVM is a ron.VM that keeps the tags that minimega sets.
type tagVM struct {
	uuid string

	mu   sync.Mutex
	tags map[string]string
}

func (vm *tagVM) GetNamespace() string        { return "" }
func (vm *tagVM) GetUUID() string             { return vm.uuid }
func (vm *tagVM) SetCCActive(bool)            {}
func (vm *tagVM) Info(string) (string, error) { return "", nil }

func (vm *tagVM) GetTags() map[string]string {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	return maps.Clone(vm.tags)
}

func (vm *tagVM) SetTag(k, v string) {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	vm.tags[k] = v
}

func (vm *tagVM) waitTag(t *testing.T, k, want string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if vm.GetTags()[k] == want {
			return
		}
	}
	t.Fatalf("tag %v = %q, want %q", k, vm.GetTags()[k], want)
}

// The agent connects to a ron server, is killed, and connects again. minimega
// must see the restart count of each agent.
func TestMinicccRestartTag(t *testing.T) {
	exe := buildMiniccc(t)
	dir := t.TempDir()
	const uuid = "a1b2c3d4-0000-4000-8000-000000000001"

	s, err := ron.NewServer(filepath.Join(dir, "ron"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Destroy()

	vm := &tagVM{uuid: uuid, tags: map[string]string{}}
	s.RegisterVM(vm)

	sock := filepath.Join(dir, "ron.sock")
	if err := s.ListenUnix(sock); err != nil {
		t.Fatal(err)
	}
	proxy := startDropProxy(t, filepath.Join(dir, "proxy.sock"), sock)

	path := filepath.Join(dir, "miniccc")
	cmd := minicccCommand(exe, "-uuid", uuid, "-family", "unix", "-parent", proxy.path, "-path", path, "-level", "error")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		cmd.Wait()
	}()

	vm.waitTag(t, "miniccc_restarts", "0")

	pid, err := os.ReadFile(filepath.Join(path, "miniccc-agent.pid"))
	if err != nil {
		t.Fatal(err)
	}
	agent, err := strconv.Atoi(string(pid))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(agent, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}

	vm.waitTag(t, "miniccc_restarts", "1")

	// A reconnect without a restart must send the count again, because a
	// failed heartbeat loses the queued tags.
	vm.SetTag("miniccc_restarts", "")
	proxy.drop()
	vm.waitTag(t, "miniccc_restarts", "1")

	// A message that the agent cannot decode must also make it connect
	// again, not only a closed connection.
	vm.SetTag("miniccc_restarts", "")
	proxy.inject([]byte("\x07garbage"))
	vm.waitTag(t, "miniccc_restarts", "1")
}

// A command that kills the agent must not run again after the restart, even
// when the server sends it again.
func TestMinicccSkipsCommandThatStoppedAgent(t *testing.T) {
	exe := buildMiniccc(t)
	dir := t.TempDir()
	const uuid = "a1b2c3d4-0000-4000-8000-000000000003"

	s, err := ron.NewServer(filepath.Join(dir, "ron"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Destroy()
	vm := &tagVM{uuid: uuid, tags: map[string]string{}}
	s.RegisterVM(vm)

	sock := filepath.Join(dir, "ron.sock")
	if err := s.ListenUnix(sock); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "miniccc")
	cmd := minicccCommand(exe, "-uuid", uuid, "-family", "unix", "-parent", sock, "-path", path, "-level", "error")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		cmd.Wait()
	}()
	vm.waitTag(t, "miniccc_restarts", "0")

	id := s.NewCommand(&ron.Command{Command: []string{"sh", "-c", "kill -9 $(cat " + filepath.Join(path, "miniccc-agent.pid") + ")"}})

	vm.waitTag(t, "miniccc_restarts", "1")
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		rows, _ := s.GetClientResponses(&id)
		if len(rows) == 1 && strings.Contains(rows[0].Stderr, "stopped while") {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("no response that skips the command: %v", rows)
		}
	}

	// the agent runs on: the command did not stop it again
	time.Sleep(3 * time.Second)
	if got := vm.GetTags()["miniccc_restarts"]; got != "1" {
		t.Fatalf("miniccc_restarts = %q, want 1", got)
	}
}

// A new binary clears the update marker when the server acknowledges its
// handshake. Until then, a supervisor restores the backup.
func TestMinicccClearsUpdateMarker(t *testing.T) {
	exe := buildMiniccc(t)
	dir := t.TempDir()
	const uuid = "a1b2c3d4-0000-4000-8000-000000000002"

	s, err := ron.NewServer(filepath.Join(dir, "ron"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Destroy()
	s.RegisterVM(&tagVM{uuid: uuid, tags: map[string]string{}})

	sock := filepath.Join(dir, "ron.sock")
	if err := s.ListenUnix(sock); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "miniccc")
	if err := os.MkdirAll(path, 0777); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(path, "miniccc-update")
	if err := os.WriteFile(marker, []byte(filepath.Join(dir, "backup")), 0600); err != nil {
		t.Fatal(err)
	}

	cmd := minicccCommand(exe, "-uuid", uuid, "-family", "unix", "-parent", sock, "-path", path, "-level", "error")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		cmd.Wait()
	}()

	for end := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if _, err := os.Stat(marker); os.IsNotExist(err) {
			return
		}
		if time.Now().After(end) {
			t.Fatal("update marker still exists after the handshake")
		}
	}
}

// dropProxy forwards unix connections to a ron server. drop closes them, so
// the agent must connect again.
type dropProxy struct {
	path string

	mu     sync.Mutex
	conns  []net.Conn
	agents []net.Conn
}

func startDropProxy(t *testing.T, path, target string) *dropProxy {
	t.Helper()

	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	p := &dropProxy{path: path}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("unix", target)
			if err != nil {
				c.Close()
				continue
			}

			p.mu.Lock()
			p.conns = append(p.conns, c, s)
			p.agents = append(p.agents, c)
			p.mu.Unlock()

			// close both ends when one side closes, as a direct connection
			pipe := func(dst, src net.Conn) {
				io.Copy(dst, src)
				dst.Close()
				src.Close()
			}
			go pipe(c, s)
			go pipe(s, c)
		}
	}()
	return p
}

func (p *dropProxy) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
	p.agents = nil
}

// inject writes b to the agents, as if the server sent it.
func (p *dropProxy) inject(b []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for _, c := range p.agents {
		c.Write(b)
	}
}
