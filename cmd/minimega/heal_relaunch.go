package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/meshheal"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// healSettle is how long heal waits after a start before it reads the log
// of the new minimega. Tests set it to zero.
var healSettle = 5 * time.Second

// healMarkWait is how long heal polls the log of the new minimega for
// "recovery failed", and healMarkEvery is the time between two reads. A
// recovery of many VMs takes longer than healSettle. Tests set both to zero.
var (
	healMarkWait  = 15 * time.Second
	healMarkEvery = 5 * time.Second
)

// healRemoteDir is the directory on the peer for the deploy binary and the
// heal logs. It is fixed, because the temp directory of the head says nothing
// about the peer. Every user can write to it, so the log redirect of the ssh
// user works when minimega runs as root.
const healRemoteDir = "/tmp"

// healHeadSane is the check that the head itself still has a network. If the
// head is cut off, every peer looks dead and heal must not relaunch them.
// ponytail: only checks for a live non-loopback interface, not a remote
// target. Probe a known third host if this proves too weak.
var healHeadSane = func() error {
	addrs, err := net.InterfaceAddrs()
	return haveNetwork(addrs, err)
}

// haveNetwork is true when addrs has a non-loopback address.
func haveNetwork(addrs []net.Addr, err error) error {
	if err != nil {
		return err
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() {
			return nil
		}
	}
	return errors.New("head has no network address")
}

// healCounter makes the remote binary names of heal unique. It starts at the
// clock so a head restart does not reuse a name.
var healCounter atomic.Int64

func init() { healCounter.Store(time.Now().Unix()) }

const (
	deployPrefix = "minimega_deploy"
	recoveryMark = "recovery failed"
)

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// probeScript is the remote liveness check. It prints PID, PGREP and UNIT
// for what it finds, NOPGREP when pgrep is missing, and PROBED at the end. The pid check also accepts a
// /proc entry, because kill -0 fails for a root process when heal is not
// root. The deploy binary is named minimega_deploy_*, so pgrep tries both
// names.
func probeScript(base string) string {
	return fmt.Sprintf(`p=$(cat %s 2>/dev/null); `+
		`if [ -n "$p" ] && { kill -0 "$p" 2>/dev/null || [ -d /proc/"$p" ]; }; then echo PID; fi; `+
		`if pgrep -x minimega >/dev/null 2>&1 || pgrep -x %s >/dev/null 2>&1; then echo PGREP; fi; `+
		`if systemctl is-active --quiet minimega 2>/dev/null || systemctl is-active --quiet docker-minimega 2>/dev/null; then echo UNIT; fi; `+
		`command -v pgrep >/dev/null 2>&1 || echo NOPGREP; `+
		`echo PROBED`, shellQuote(filepath.Join(base, "minimega.pid")), deployPrefix)
}

// newestScript prints the newest executable remote deploy binary, if any. It
// first removes the part files of copies that stopped half way. Heal runs one
// copy at a time for a host, so no copy is in flight now.
func newestScript(dir string) string {
	return fmt.Sprintf(`rm -f %s/.heal_part_* 2>/dev/null; d=$(ls -1t %s/%s_* 2>/dev/null | head -n 1); `+
		`if [ -n "$d" ] && [ -x "$d" ]; then echo "BIN $d"; fi; echo PROBED`,
		shellQuote(dir), shellQuote(dir), deployPrefix)
}

// installScript makes the copied file part the deploy binary bin. It prints
// PROBED only when both steps worked. A copy that stopped half way never
// gets the final name, so it is never reused. The part name does not match
// the deploy_* pattern of newestScript.
func installScript(part, bin string) string {
	return fmt.Sprintf(`if chmod 755 %s && mv -f %s %s; then echo PROBED; else rm -f %s; fi`,
		shellQuote(part), shellQuote(part), shellQuote(bin), shellQuote(part))
}

// pruneScript removes every deploy binary except the newest.
func pruneScript(dir string) string {
	return fmt.Sprintf(`ls -1t %s/%s_* 2>/dev/null | tail -n +2 | while read -r f; do rm -f -- "$f"; done`,
		shellQuote(dir), deployPrefix)
}

// markScript prints FAILED when a heal log of this run has the recovery
// failure of minimega.
func markScript(logPath string) string {
	return fmt.Sprintf(`if grep -qs %s %s %s; then echo FAILED; fi; echo PROBED`,
		shellQuote(recoveryMark), shellQuote(logPath), shellQuote(logPath+".err"))
}

// hasLine reports whether out has a line equal to want.
func hasLine(out, want string) bool {
	for _, l := range strings.Split(out, "\n") {
		if strings.TrimSpace(l) == want {
			return true
		}
	}
	return false
}

// remoteBin returns the path after "BIN " in out, or "".
func remoteBin(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(l), "BIN "); ok {
			return p
		}
	}
	return ""
}

// healProbe runs one remote script and checks that it ran to the end. The
// script runs under sh, because the login shell of the user can be csh or fish.
func healProbe(ctx context.Context, host, user, script string) (string, error) {
	out, err := healSSHOutput(ctx, host, user, "sh -c "+shellQuote(script))
	if err != nil {
		return "", err
	}
	if !hasLine(out, "PROBED") {
		return "", errors.New("remote check gave no answer")
	}
	return out, nil
}

// healSleep waits d or until ctx ends.
func healSleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// healRelaunch starts minimega on one dead peer. It never starts a second
// one: a live pid, a live process, or a unit that is not opted in stops it.
// The caller dials the peer after RelaunchOK. The error text has no ssh
// output.
func healRelaunch(ctx context.Context, h meshheal.Host, user string, sudo bool) (meshheal.ResultKind, error) {
	snap := deploySnapshot()
	flags := meshheal.RelaunchFlags(h.Flags, snap.flags)
	base := meshheal.BaseOf(flags)
	if len(h.Flags) == 0 {
		log.Warn("heal: %s has no stored flags, using the head flags", h.SSHName)
	} else if meshheal.BaseMismatch(h.Flags, snap.flags) {
		log.Warn("heal: %s base %s differs from the head base %s", h.SSHName, base, meshheal.BaseOf(snap.flags))
	}

	if err := healHeadSane(); err != nil {
		return meshheal.RelaunchErr, fmt.Errorf("head check: %v", err)
	}

	out, err := healProbe(ctx, h.SSHName, user, probeScript(base))
	if err != nil {
		return meshheal.RelaunchErr, err
	}
	if hasLine(out, "PID") || hasLine(out, "PGREP") {
		return meshheal.RelaunchAlive, nil
	}
	// Without pgrep and a pid file the check is blind: do not guess.
	if hasLine(out, "NOPGREP") {
		return meshheal.RelaunchErr, errors.New("pgrep is missing on the host, cannot check for a live minimega")
	}
	if hasLine(out, "UNIT") && !h.RelaunchOptIn {
		return meshheal.RelaunchErr, errors.New("a service unit runs minimega and relaunch is not opted in")
	}

	dir := healRemoteDir
	out, err = healProbe(ctx, h.SSHName, user, newestScript(dir))
	if err != nil {
		return meshheal.RelaunchErr, err
	}
	bin := remoteBin(out)
	if bin == "" {
		bin = filepath.Join(dir, meshheal.RemoteName(deployPrefix, h.SSHName, int(healCounter.Add(1))))
		part := filepath.Join(dir, ".heal_part_"+filepath.Base(bin))
		if err := deployCopyCtx(ctx, h.SSHName, user, part); err != nil {
			return meshheal.RelaunchErr, fmt.Errorf("copy: %v", err)
		}
		if _, err := healProbe(ctx, h.SSHName, user, installScript(part, bin)); err != nil {
			return meshheal.RelaunchErr, fmt.Errorf("copy: %v", err)
		}
	}

	logPath := healLogPath(dir, h.SSHName)
	run := deploySettings{flags: snap.flags, stdout: logPath, stderr: logPath + ".err"}
	if err := deployRunCtx(ctx, h.SSHName, user, bin, sudo, h.Flags, run); err != nil {
		return meshheal.RelaunchErr, fmt.Errorf("start: %v", err)
	}

	if healRecoveryFailed(ctx, h.SSHName, user, logPath) {
		return meshheal.RelaunchRecoveryFailed, nil
	}

	// An old copy is not worth an error. healRun logs a failure at debug.
	// The copy is never a partial file, so the newest one is safe to keep.
	_, _ = healSSHOutput(ctx, h.SSHName, user, "sh -c "+shellQuote(pruneScript(dir)))
	return meshheal.RelaunchOK, nil
}

// healRecoveryFailed waits healSettle, then reads the log of the new minimega
// until it shows "recovery failed" or healMarkWait has passed.
func healRecoveryFailed(ctx context.Context, host, user, logPath string) bool {
	healSleep(ctx, healSettle)
	end := time.Now().Add(healMarkWait)
	for {
		if out, err := healProbe(ctx, host, user, markScript(logPath)); err == nil && hasLine(out, "FAILED") {
			return true
		}
		if ctx.Err() != nil || !time.Now().Before(end) {
			return false
		}
		healSleep(ctx, healMarkEvery)
	}
}
