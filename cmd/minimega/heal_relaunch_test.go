package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/meshheal"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// remote fakes one host. Each field is the answer to one remote script.
type remote struct {
	probe, newest, mark string
	probeErr, scpErr    error
	startErr, pruneErr  error
	installErr          error
	markSeq             []string // answers of mark, one for each read, before r.mark
	raw                 []string // the last argument of every ssh call
	calls               []string // "scp", "install", "start", "prune", "probe", "newest", "mark"
	started, scpTo      string
}

// unsh returns the script inside "sh -c '<script>'". Other text is returned as is.
func unsh(s string) string {
	q, ok := strings.CutPrefix(s, "sh -c ")
	if !ok {
		return s
	}
	return strings.ReplaceAll(q[1:len(q)-1], `'\''`, "'")
}

// launchLine returns the minimega start line of a heal start command.
func launchLine(s string) string {
	_, line, _ := strings.Cut(unsh(s), "|| exit 1; ")
	return line
}

func (r *remote) install(t *testing.T) {
	old, oldSettle, oldSane := sshRunner, healSettle, healHeadSane
	oldWait, oldEvery := healMarkWait, healMarkEvery
	healSettle, healMarkWait, healMarkEvery = 0, 0, 0
	healHeadSane = func() error { return nil }
	sshRunner = func(ctx context.Context, args ...string) (string, error) {
		last := unsh(args[len(args)-1])
		if args[0] == "ssh" {
			r.raw = append(r.raw, args[len(args)-1])
		}
		switch {
		case args[0] == "scp":
			r.calls, r.scpTo = append(r.calls, "scp"), last
			return "scp secret", r.scpErr
		case strings.HasPrefix(last, "p=$(cat"):
			r.calls = append(r.calls, "probe")
			return r.probe, r.probeErr
		case strings.Contains(last, "d=$(ls"):
			r.calls = append(r.calls, "newest")
			return r.newest, nil
		case strings.Contains(last, "mv -f"):
			r.calls = append(r.calls, "install")
			if r.installErr != nil {
				return "", nil // the script prints no PROBED
			}
			return "PROBED", nil
		case strings.Contains(last, "tail -n +2"):
			r.calls = append(r.calls, "prune")
			return "", r.pruneErr
		case strings.HasPrefix(last, "if grep"):
			r.calls = append(r.calls, "mark")
			if len(r.markSeq) > 0 {
				out := r.markSeq[0]
				r.markSeq = r.markSeq[1:]
				return out, nil
			}
			return r.mark, nil
		case strings.Contains(last, "nohup"):
			r.calls, r.started = append(r.calls, "start"), launchLine(args[len(args)-1])
			return "", r.startErr
		}
		t.Fatalf("unexpected command %v", args)
		return "", nil
	}
	t.Cleanup(func() {
		sshRunner, healSettle, healHeadSane = old, oldSettle, oldSane
		healMarkWait, healMarkEvery = oldWait, oldEvery
	})
}

func relaunch(t *testing.T, r *remote, h meshheal.Host) (meshheal.ResultKind, error) {
	t.Helper()
	r.install(t)
	return healRelaunch(context.Background(), h, "u", true)
}

func TestRelaunchAlive(t *testing.T) {
	for _, probe := range []string{"PID\nPROBED\n", "PGREP\nPROBED\n", "PID\nPGREP\nUNIT\nPROBED"} {
		r := &remote{probe: probe}
		k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"})
		if k != meshheal.RelaunchAlive || err != nil {
			t.Errorf("%q: %v %v", probe, k, err)
		}
		if len(r.calls) != 1 {
			t.Errorf("%q: calls %v", probe, r.calls)
		}
	}
}

func TestRelaunchProbeFails(t *testing.T) {
	r := &remote{probeErr: errors.New("ssh down")}
	if k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"}); k != meshheal.RelaunchErr || err == nil {
		t.Error(k, err)
	}
	// ssh worked but the script did not run to the end
	r = &remote{probe: "Welcome banner\n"}
	if k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"}); k != meshheal.RelaunchErr || err == nil {
		t.Error(k, err)
	}
	if len(r.calls) != 1 {
		t.Error(r.calls)
	}
}

func TestRelaunchUnit(t *testing.T) {
	r := &remote{probe: "UNIT\nPROBED\n"}
	if k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"}); k != meshheal.RelaunchErr || err == nil {
		t.Error(k, err)
	}
	if len(r.calls) != 1 {
		t.Error(r.calls)
	}

	r = &remote{probe: "UNIT\nPROBED\n", newest: "BIN /tmp/minimega_deploy_9\nPROBED\n", mark: "PROBED"}
	if k, err := relaunch(t, r, meshheal.Host{SSHName: "h1", RelaunchOptIn: true}); k != meshheal.RelaunchOK || err != nil {
		t.Error(k, err)
	}
}

func TestRelaunchReuseBinary(t *testing.T) {
	r := &remote{probe: "PROBED\n", newest: "junk\nBIN /tmp/minimega_deploy_9\nPROBED\n", mark: "PROBED\n"}
	h := meshheal.Host{SSHName: "h1", Flags: []string{"-base=/b", "-force=true"}}
	k, err := relaunch(t, r, h)
	if k != meshheal.RelaunchOK || err != nil {
		t.Fatal(k, err)
	}
	if got := strings.Join(r.calls, " "); got != "probe newest start mark prune" {
		t.Error(got)
	}
	want := "sudo -b nohup /tmp/minimega_deploy_9 -base=/b -force=true -recover=true -force=false > /tmp/heal_h1.log 2> /tmp/heal_h1.log.err &"
	if r.started != want {
		t.Errorf("got %q want %q", r.started, want)
	}
}

func TestRelaunchCopy(t *testing.T) {
	r := &remote{probe: "PROBED", newest: "PROBED", mark: "PROBED"}
	k, err := relaunch(t, r, meshheal.Host{SSHName: "h1.example"})
	if k != meshheal.RelaunchOK || err != nil {
		t.Fatal(k, err)
	}
	if got := strings.Join(r.calls, " "); got != "probe newest scp install start mark prune" {
		t.Error(got)
	}
	want := "u@h1.example:/tmp/.heal_part_minimega_deploy_h1_example_"
	if !strings.HasPrefix(r.scpTo, want) {
		t.Errorf("scp to %q, want prefix %q", r.scpTo, want)
	}
	if !strings.Contains(r.started, "> /tmp/heal_h1_example.log 2> /tmp/heal_h1_example.log.err &") {
		t.Error(r.started)
	}
	// every copy gets a new name
	first := r.scpTo
	r2 := &remote{probe: "PROBED", newest: "PROBED", mark: "PROBED"}
	relaunch(t, r2, meshheal.Host{SSHName: "h1.example"})
	if r2.scpTo == first {
		t.Error("remote name was reused")
	}
}

func TestRelaunchErrors(t *testing.T) {
	r := &remote{probe: "PROBED", newest: "PROBED", scpErr: errors.New("exit 1")}
	k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"})
	if k != meshheal.RelaunchErr || err == nil || strings.Contains(err.Error(), "secret") {
		t.Error(k, err)
	}
	if got := strings.Join(r.calls, " "); got != "probe newest scp" {
		t.Error(got)
	}

	r = &remote{probe: "PROBED", newest: "BIN /x\nPROBED", startErr: errors.New("exit 1")}
	if k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"}); k != meshheal.RelaunchErr || err == nil {
		t.Error(k, err)
	}
	if got := strings.Join(r.calls, " "); got != "probe newest start" {
		t.Error(got)
	}
}

func TestRelaunchPruneFailureIsNotFatal(t *testing.T) {
	r := &remote{probe: "PROBED", newest: "BIN /x\nPROBED", mark: "PROBED", pruneErr: errors.New("x")}
	if k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"}); k != meshheal.RelaunchOK || err != nil {
		t.Error(k, err)
	}
}

func TestRelaunchRecoveryFailed(t *testing.T) {
	r := &remote{probe: "PROBED", newest: "BIN /x\nPROBED", mark: "FAILED\nPROBED"}
	if k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"}); k != meshheal.RelaunchRecoveryFailed || err != nil {
		t.Error(k, err)
	}
}

func TestRelaunchHeadNotSane(t *testing.T) {
	r := &remote{}
	r.install(t)
	healHeadSane = func() error { return errors.New("no net") }
	k, err := healRelaunch(context.Background(), meshheal.Host{SSHName: "h1"}, "", false)
	if k != meshheal.RelaunchErr || err == nil || len(r.calls) != 0 {
		t.Error(k, err, r.calls)
	}
}

func TestRelaunchBadTarget(t *testing.T) {
	r := &remote{}
	r.install(t)
	k, err := healRelaunch(context.Background(), meshheal.Host{SSHName: "-oProxy"}, "", false)
	if k != meshheal.RelaunchErr || err == nil || len(r.calls) != 0 {
		t.Error(k, err, r.calls)
	}
}

func TestRelaunchBaseWarning(t *testing.T) {
	var buf bytes.Buffer
	log.AddLogger("healtest", &buf, log.WARN, false)
	defer log.DelLogger("healtest")

	run := func(flags []string) string {
		buf.Reset()
		r := &remote{probe: "PID\nPROBED"}
		relaunch(t, r, meshheal.Host{SSHName: "h1", Flags: flags})
		return buf.String()
	}
	if got := run([]string{"-base=/other"}); !strings.Contains(got, "differs") || !strings.Contains(got, "/other") {
		t.Error(got)
	}
	if got := run([]string{"-level=debug"}); got != "" { // same base as the head
		t.Error(got)
	}
	// nothing stored: the head flags are used, so no comparison, but a note
	if got := run(nil); !strings.Contains(got, "no stored flags") {
		t.Error(got)
	}
	deployMu.Lock()
	deployFlags = []string{"-base=/headbase"}
	deployMu.Unlock()
	defer func() { deployMu.Lock(); deployFlags = nil; deployMu.Unlock() }()
	if got := run(nil); strings.Contains(got, "differs") {
		t.Error(got)
	}
}

func TestHaveNetwork(t *testing.T) {
	lo := &net.IPNet{IP: net.ParseIP("127.0.0.1")}
	eth := &net.IPNet{IP: net.ParseIP("10.0.0.1")}
	boom := errors.New("boom")
	for _, c := range []struct {
		addrs []net.Addr
		err   error
		ok    bool
	}{
		{[]net.Addr{lo, eth}, nil, true},
		{[]net.Addr{lo}, nil, false},
		{[]net.Addr{&net.UnixAddr{Name: "x"}}, nil, false},
		{nil, nil, false},
		{[]net.Addr{eth}, boom, false},
	} {
		if got := haveNetwork(c.addrs, c.err) == nil; got != c.ok {
			t.Errorf("%v %v: ok=%v", c.addrs, c.err, got)
		}
	}
	if err := haveNetwork(nil, errors.New("boom")); err == nil || err.Error() != "boom" {
		t.Error(err)
	}
	_ = healHeadSane() // the real check runs
}

func TestRelaunchScripts(t *testing.T) {
	if got := shellQuote("a'b c"); got != `'a'\''b c'` {
		t.Error(got)
	}
	if s := probeScript("/b ase"); !strings.Contains(s, "cat '/b ase/minimega.pid'") || !strings.Contains(s, "pgrep -x minimega_deploy") {
		t.Error(s)
	}
	if s := newestScript("/t"); !strings.Contains(s, "ls -1t '/t'/minimega_deploy_*") {
		t.Error(s)
	}
	if s := pruneScript("/t"); !strings.Contains(s, "ls -1t '/t'/minimega_deploy_* 2>/dev/null | tail -n +2") {
		t.Error(s)
	}
	if s := markScript("/l"); !strings.Contains(s, "grep -qs 'recovery failed' '/l' '/l.err'") {
		t.Error(s)
	}
	if !hasLine("a\n PID \nb", "PID") || hasLine("a PID", "PID") || hasLine("", "PID") {
		t.Error("hasLine")
	}
	if remoteBin("x\n BIN /p q \n") != "/p q" || remoteBin("BINX /p") != "" || remoteBin("") != "" {
		t.Error("remoteBin")
	}
}

func TestHealSleep(t *testing.T) {
	start := time.Now()
	healSleep(context.Background(), 0)
	healSleep(context.Background(), -time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	healSleep(ctx, time.Hour) // returns at once
	healSleep(context.Background(), 20*time.Millisecond)
	if d := time.Since(start); d < 20*time.Millisecond || d > 5*time.Second {
		t.Error(d)
	}
}

func TestRelaunchNoPgrep(t *testing.T) {
	r := &remote{probe: "NOPGREP\nPROBED\n"}
	k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"})
	if k != meshheal.RelaunchErr || err == nil || !strings.Contains(err.Error(), "pgrep") {
		t.Error(k, err)
	}
	if len(r.calls) != 1 {
		t.Error(r.calls)
	}
	// a live pid is found without pgrep
	r = &remote{probe: "PID\nNOPGREP\nPROBED\n"}
	if k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"}); k != meshheal.RelaunchAlive || err != nil {
		t.Error(k, err)
	}
}

func TestRelaunchInstallFails(t *testing.T) {
	r := &remote{probe: "PROBED", newest: "PROBED", installErr: errors.New("x")}
	k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"})
	if k != meshheal.RelaunchErr || err == nil || !strings.Contains(err.Error(), "copy") {
		t.Error(k, err)
	}
	// the part file is never started
	if got := strings.Join(r.calls, " "); got != "probe newest scp install" {
		t.Error(got)
	}
}

func TestRelaunchRunsUnderSh(t *testing.T) {
	r := &remote{probe: "PROBED", newest: "PROBED", mark: "PROBED"}
	if k, err := relaunch(t, r, meshheal.Host{SSHName: "h1"}); k != meshheal.RelaunchOK || err != nil {
		t.Fatal(k, err)
	}
	if len(r.raw) != 6 { // probe newest install start mark prune
		t.Fatal(r.raw)
	}
	for _, c := range r.raw {
		if !strings.HasPrefix(c, "sh -c '") || !strings.HasSuffix(c, "'") {
			t.Errorf("not run under sh: %q", c)
		}
	}
}

func TestRelaunchPollsForRecoveryFailure(t *testing.T) {
	r := &remote{probe: "PROBED", newest: "BIN /x\nPROBED", markSeq: []string{"PROBED", "PROBED", "FAILED\nPROBED"}}
	r.install(t)
	healMarkWait, healMarkEvery = time.Minute, time.Millisecond
	k, err := healRelaunch(context.Background(), meshheal.Host{SSHName: "h1"}, "u", true)
	if k != meshheal.RelaunchRecoveryFailed || err != nil {
		t.Fatal(k, err)
	}
	if got := strings.Join(r.calls, " "); got != "probe newest start mark mark mark" {
		t.Error(got) // no prune after a failed recovery
	}

	// no failure: the reads go on until the wait ends, then the old copies go
	r = &remote{probe: "PROBED", newest: "BIN /x\nPROBED", mark: "PROBED"}
	r.install(t)
	healMarkWait, healMarkEvery = 60*time.Millisecond, 5*time.Millisecond
	if k, _ := healRelaunch(context.Background(), meshheal.Host{SSHName: "h1"}, "u", true); k != meshheal.RelaunchOK {
		t.Fatal(k)
	}
	marks := strings.Count(strings.Join(r.calls, " "), "mark")
	if marks < 3 || marks > 14 || r.calls[len(r.calls)-1] != "prune" {
		t.Error(marks, r.calls)
	}

	// a cancelled context stops the reads
	r = &remote{probe: "PROBED", newest: "BIN /x\nPROBED", mark: "PROBED"}
	r.install(t)
	healMarkWait, healMarkEvery = time.Hour, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if healRecoveryFailed(ctx, "h1", "u", "/l") {
		t.Error("failed")
	}
	if got := strings.Join(r.calls, " "); got != "mark" {
		t.Error(got)
	}
}

// sh runs script with /bin/sh and PATH set to path, like the remote shell.
func sh(t *testing.T, path, script string) (string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = []string{"PATH=" + path}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// stub makes an executable shell script named name in dir.
func stub(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// The remote scripts run in a real sh.
func TestProbeScriptInSh(t *testing.T) {
	base, bin := t.TempDir(), t.TempDir()
	empty := t.TempDir()
	script := probeScript(base)

	// no pgrep: the probe says so and still ends
	out, err := sh(t, empty, script)
	if err != nil || !hasLine(out, "NOPGREP") || !hasLine(out, "PROBED") || hasLine(out, "PID") || hasLine(out, "PGREP") {
		t.Errorf("no pgrep: %q %v", out, err)
	}

	// pgrep that finds nothing
	stub(t, bin, "pgrep", "exit 1")
	out, err = sh(t, bin, script)
	if err != nil || hasLine(out, "NOPGREP") || hasLine(out, "PGREP") || !hasLine(out, "PROBED") {
		t.Errorf("pgrep none: %q %v", out, err)
	}

	// pgrep that finds the deploy name only
	stub(t, bin, "pgrep", `[ "$2" = minimega_deploy ]`)
	if out, _ := sh(t, bin, script); !hasLine(out, "PGREP") {
		t.Errorf("pgrep deploy: %q", out)
	}
	stub(t, bin, "pgrep", `[ "$2" = minimega ]`)
	if out, _ := sh(t, bin, script); !hasLine(out, "PGREP") {
		t.Errorf("pgrep minimega: %q", out)
	}

	// a pid file with a live pid, and with a dead one
	stub(t, bin, "pgrep", "exit 1")
	pid := filepath.Join(base, "minimega.pid")
	os.WriteFile(pid, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644)
	if out, _ := sh(t, bin+":/bin:/usr/bin", script); !hasLine(out, "PID") {
		t.Errorf("live pid: %q", out)
	}
	os.WriteFile(pid, []byte("999999999\n"), 0o644)
	if out, _ := sh(t, bin+":/bin:/usr/bin", script); hasLine(out, "PID") {
		t.Errorf("dead pid: %q", out)
	}

	// systemctl says a unit is active
	stub(t, bin, "systemctl", `[ "$3" = docker-minimega ]`)
	if out, _ := sh(t, bin, script); !hasLine(out, "UNIT") {
		t.Errorf("unit: %q", out)
	}
	stub(t, bin, "systemctl", "exit 3")
	if out, _ := sh(t, bin, script); hasLine(out, "UNIT") {
		t.Errorf("no unit: %q", out)
	}
}

func TestBinaryScriptsInSh(t *testing.T) {
	dir := t.TempDir()
	path := "/bin:/usr/bin"
	mk := func(name string, mode os.FileMode, age time.Duration) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), mode); err != nil {
			t.Fatal(err)
		}
		tm := time.Now().Add(-age)
		os.Chtimes(p, tm, tm)
		return p
	}

	if out, err := sh(t, path, newestScript(dir)); err != nil || remoteBin(out) != "" || !hasLine(out, "PROBED") {
		t.Errorf("empty dir: %q %v", out, err)
	}
	old := mk("minimega_deploy_1", 0o755, 3*time.Hour)
	mid := mk("minimega_deploy_2", 0o755, 2*time.Hour)
	// a copy that stopped half way is newer, and has a name that the pattern
	// skips. The script removes it.
	part := mk(".heal_part_minimega_deploy_3", 0o755, time.Minute)
	if out, _ := sh(t, path, newestScript(dir)); remoteBin(out) != mid {
		t.Errorf("newest: %q", out)
	}
	if _, err := os.Stat(part); err == nil {
		t.Error("part file kept")
	}
	// the newest file is not executable: no reuse
	mk("minimega_deploy_4", 0o644, time.Hour)
	if out, _ := sh(t, path, newestScript(dir)); remoteBin(out) != "" {
		t.Errorf("not executable: %q", out)
	}

	// prune keeps the newest and leaves a part file
	part = mk(".heal_part_minimega_deploy_5", 0o755, time.Minute)
	if out, err := sh(t, path, pruneScript(dir)); err != nil {
		t.Fatal(out, err)
	}
	for p, want := range map[string]bool{old: false, mid: false, filepath.Join(dir, "minimega_deploy_4"): true, part: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s exists=%v, want %v", p, err == nil, want)
		}
	}
}

func TestInstallScriptInSh(t *testing.T) {
	dir := t.TempDir()
	part, bin := filepath.Join(dir, "part"), filepath.Join(dir, "bin x")
	os.WriteFile(part, []byte("data"), 0o600)
	out, err := sh(t, "/bin:/usr/bin", installScript(part, bin))
	if err != nil || !hasLine(out, "PROBED") {
		t.Fatal(out, err)
	}
	st, err := os.Stat(bin)
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Error(st, err)
	}
	if _, err := os.Stat(part); err == nil {
		t.Error("part file kept")
	}

	// no part file: no PROBED, so the caller fails
	out, _ = sh(t, "/bin:/usr/bin", installScript(part, bin))
	if hasLine(out, "PROBED") {
		t.Error(out)
	}
}

func TestMarkScriptInSh(t *testing.T) {
	dir := t.TempDir()
	logf := filepath.Join(dir, "l")
	for _, c := range []struct {
		file, text string
		want       bool
	}{
		{logf, "mesh up\nrecovery failed: x\n", true},
		{logf + ".err", "FATAL recovery failed\n", true},
		{logf, "all fine\n", false},
	} {
		os.Remove(logf)
		os.Remove(logf + ".err")
		os.WriteFile(c.file, []byte(c.text), 0o644)
		out, err := sh(t, "/bin:/usr/bin", markScript(logf))
		if err != nil || hasLine(out, "FAILED") != c.want || !hasLine(out, "PROBED") {
			t.Errorf("%q: %q %v", c.text, out, err)
		}
	}
	// no files: no failure
	os.Remove(logf)
	os.Remove(logf + ".err")
	if out, _ := sh(t, "/bin:/usr/bin", markScript(logf)); hasLine(out, "FAILED") {
		t.Error(out)
	}
}

// The start command runs in a real sh. Heal logs in a place the ssh user can
// write, and a log that cannot be opened stops the start.
func TestStartCommandInSh(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	prog := filepath.Join(dir, "prog")
	os.WriteFile(prog, []byte("#!/bin/sh\necho \"$@\" > "+marker+"\n"), 0o755)
	stubs := t.TempDir()
	stub(t, stubs, "sudo", `[ "$1" = -b ] && shift; exec "$@"`) // sudo -b, without the sudo
	path := stubs + ":/bin:/usr/bin"

	// the command that ssh would run on the peer
	var remoteCmd string
	old := sshRunner
	sshRunner = func(ctx context.Context, args ...string) (string, error) {
		remoteCmd = args[len(args)-1]
		return "", nil
	}
	defer func() { sshRunner = old }()
	start := func(logPath string, sudo bool) (string, error) {
		os.Remove(marker)
		snap := deploySettings{stdout: logPath, stderr: logPath + ".err"}
		if err := deployRunCtx(context.Background(), "h", "", prog, sudo, nil, snap); err != nil {
			t.Fatal(err)
		}
		// the login shell of the peer runs the command
		return sh(t, path, remoteCmd)
	}
	started := func() bool {
		for i := 0; i < 100; i++ {
			if b, err := os.ReadFile(marker); err == nil && strings.Contains(string(b), "-recover=true") {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}

	for _, sudo := range []bool{false, true} {
		out, err := start(filepath.Join(dir, "heal.log"), sudo)
		if err != nil || !started() {
			t.Errorf("sudo=%v: not started: %q %v", sudo, out, err)
		}
	}

	// the parent of the log is a file, so the redirect cannot work, as for a
	// user that cannot write the directory
	out, err := start(filepath.Join("/dev/null", "heal.log"), true)
	if err == nil {
		t.Errorf("start hid a failed redirect: %q", out)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Error("minimega started without a log")
	}
}
