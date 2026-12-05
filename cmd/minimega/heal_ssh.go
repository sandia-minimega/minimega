package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/meshheal"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// sshRunner runs one external command. Manual deploy and heal share it.
// Tests replace it with a fake.
var sshRunner = processWrapperContext

// healTimeout is the deadline for one heal ssh or scp command.
var healTimeout = 60 * time.Second

// Option lists for ssh and scp. The manual deploy keeps its old option. Heal
// never prompts, gives up on a dead host, and trusts a new host key once.
var (
	manualSSHOpts = []string{"-o", "StrictHostKeyChecking=no"}
	healSSHOpts   = []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}
)

func target(user, host string) string {
	if user != "" {
		return user + "@" + host
	}
	return host
}

// scpArgs builds the scp command line that copies src to host:remotePath.
func scpArgs(opts []string, src, user, host, remotePath string) []string {
	args := append([]string{"scp", "-B"}, opts...)
	return append(args, src, fmt.Sprintf("%v:%v", target(user, host), remotePath))
}

// sshArgs builds the ssh command line that runs remote on host.
func sshArgs(opts []string, user, host, remote string) []string {
	args := append([]string{"ssh"}, opts...)
	return append(args, target(user, host), remote)
}

// healRun runs args with the heal deadline. ssh output is logged at debug only.
func healRun(ctx context.Context, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, healTimeout)
	defer cancel()

	out, err := sshRunner(ctx, args...)
	log.Debug("heal %v: err=%v output=%q", args, err, out)
	return out, err
}

// checkTarget refuses an ssh user or host that ssh could read as an option.
func checkTarget(user, host string) error {
	if !meshheal.ValidName(host) || (user != "" && !meshheal.ValidName(user)) {
		return fmt.Errorf("bad ssh target %q %q", user, host)
	}
	return nil
}

// deployCopyCtx is deployCopy for heal. It copies this binary to one host.
// The error has no ssh output: healRun logs it at debug.
func deployCopyCtx(ctx context.Context, host, user, remotePath string) error {
	if err := checkTarget(user, host); err != nil {
		return err
	}
	src := fmt.Sprintf("/proc/%v/exe", os.Getpid())
	_, err := healRun(ctx, scpArgs(healSSHOpts, src, user, host, remotePath))
	return err
}

// deployRunCtx is deployRun for heal. It starts minimega on one host. flags
// are the stored flags of the host. When there are none, it uses the head
// flags in snap. It always ends them with -recover=true -force=false. Heal
// passes its own log paths in snap, and no global is read here.
func deployRunCtx(ctx context.Context, host, user, remotePath string, sudo bool, flags []string, snap deploySettings) error {
	if err := checkTarget(user, host); err != nil {
		return err
	}
	stdout, stderr := snap.stdout, snap.stderr
	if stdout == "" {
		stdout = "/dev/null"
	}
	if stderr == "" {
		stderr = "/dev/null"
	}
	all := strings.Join(meshheal.RelaunchFlags(flags, snap.flags), " ")
	// The redirect runs in the shell of the ssh user, before sudo. A start
	// line that ends in "&" hides a failed redirect, so open both files first
	// and stop when that fails. The line runs under sh: the login shell can
	// be csh or fish.
	cmd := fmt.Sprintf(": >> %s && : >> %s || exit 1; %s",
		shellQuote(stdout), shellQuote(stderr), deployLaunchCommand(remotePath, all, stdout, stderr, sudo))
	_, err := healRun(ctx, sshArgs(healSSHOpts, user, host, "sh -c "+shellQuote(cmd)))
	return err
}

// healLogPath returns the file on the remote host that gets the output of a
// healed minimega.
func healLogPath(base, host string) string {
	return filepath.Join(base, meshheal.LogName(host))
}

// healSSHOutput runs one bounded remote command on host and returns its
// output, for pid, pgrep and systemctl checks. The error has no output.
func healSSHOutput(ctx context.Context, host, user, remote string) (string, error) {
	if err := checkTarget(user, host); err != nil {
		return "", err
	}
	out, err := healRun(ctx, sshArgs(healSSHOpts, user, host, remote))
	if err != nil {
		return "", err
	}
	return out, nil
}
