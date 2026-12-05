package main

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

type call struct {
	args     []string
	deadline bool
}

func fakeRunner(t *testing.T, out string, err error) *[]call {
	var calls []call
	old := sshRunner
	sshRunner = func(ctx context.Context, args ...string) (string, error) {
		_, ok := ctx.Deadline()
		calls = append(calls, call{args, ok})
		return out, err
	}
	t.Cleanup(func() { sshRunner = old })
	return &calls
}

func TestHealArgv(t *testing.T) {
	calls := fakeRunner(t, "", nil)
	ctx := context.Background()
	bin := fmt.Sprintf("/proc/%v/exe", os.Getpid())
	h := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=accept-new"}

	if err := deployCopyCtx(ctx, "h1", "root", "/tmp/m"); err != nil {
		t.Fatal(err)
	}
	if err := deployCopyCtx(ctx, "h1", "", "/tmp/m"); err != nil {
		t.Fatal(err)
	}
	snap := deploySettings{flags: []string{"-base=/b", "-recover=false", "-force=true"}}
	if err := deployRunCtx(ctx, "h1", "root", "/tmp/m", true, nil, snap); err != nil {
		t.Fatal(err)
	}
	out, err := healSSHOutput(ctx, "h1", "", "pgrep minimega")
	if err != nil || out != "" {
		t.Fatal(out, err)
	}

	want := [][]string{
		append(append([]string{"scp", "-B"}, h...), bin, "root@h1:/tmp/m"),
		append(append([]string{"scp", "-B"}, h...), bin, "h1:/tmp/m"),
		nil, // the start line, checked below
		append(append([]string{"ssh"}, h...), "h1", "pgrep minimega"),
	}
	start := (*calls)[2].args
	if !reflect.DeepEqual(start[:len(start)-1], append(append([]string{"ssh"}, h...), "root@h1")) ||
		!strings.HasPrefix(start[len(start)-1], "sh -c ") ||
		unsh(start[len(start)-1]) != ": >> '/dev/null' && : >> '/dev/null' || exit 1; "+
			"sudo -b nohup /tmp/m -base=/b -recover=false -force=true -recover=true -force=false > /dev/null 2> /dev/null &" {
		t.Errorf("start: %v", start)
	}
	want[2] = start
	for i, w := range want {
		if !reflect.DeepEqual((*calls)[i].args, w) {
			t.Errorf("call %d: got %v want %v", i, (*calls)[i].args, w)
		}
		if !(*calls)[i].deadline {
			t.Errorf("call %d: no deadline", i)
		}
	}
}

func TestHealRunStdoutStderr(t *testing.T) {
	calls := fakeRunner(t, "", nil)
	// The heal log path comes from the snapshot, not from the CLI globals.
	deployStdout, deployStderr = "/cli-o", "/cli-e"
	defer func() { deployStdout, deployStderr = "", "" }()
	snap := deploySettings{stdout: "/o", stderr: "/e"}
	if err := deployRunCtx(context.Background(), "h", "", "/m", false, nil, snap); err != nil {
		t.Fatal(err)
	}
	if got := launchLine((*calls)[0].args[len((*calls)[0].args)-1]); got != "nohup /m -recover=true -force=false > /o 2>/e &" {
		t.Error(got)
	}
}

func TestHealRunFlags(t *testing.T) {
	calls := fakeRunner(t, "", nil)
	head := []string{"-base=/b", "-recover=false", "-force=true"}
	for _, c := range []struct {
		stored []string
		want   string
	}{
		{nil, "-base=/b -recover=false -force=true -recover=true -force=false"},
		{[]string{"-base=/s", "-force=true"}, "-base=/s -force=true -recover=true -force=false"},
		{[]string{"-base=/s", "--", "x"}, "-base=/s -recover=true -force=false"},
	} {
		if err := deployRunCtx(context.Background(), "h", "", "/m", false, c.stored, deploySettings{flags: head}); err != nil {
			t.Fatal(err)
		}
		got := launchLine((*calls)[len(*calls)-1].args[len((*calls)[len(*calls)-1].args)-1])
		if want := "nohup /m " + c.want + " > /dev/null 2>/dev/null &"; got != want {
			t.Errorf("got %q want %q", got, want)
		}
	}
}

func TestDeploySnapshot(t *testing.T) {
	deployMu.Lock()
	deployFlags, deployStdout, deployStderr = []string{"-a=1"}, "/o", "/e"
	deployMu.Unlock()
	defer func() { deployFlags, deployStdout, deployStderr = nil, "", "" }()

	snap := deploySnapshot()
	if !reflect.DeepEqual(snap, deploySettings{[]string{"-a=1", "-nostdin=true"}, "/o", "/e"}) {
		t.Errorf("%+v", snap)
	}
	if got := deployGetFlags(); got != "-a=1 -nostdin=true" {
		t.Error(got)
	}
	deployMu.Lock()
	deployFlags = []string{"-nostdin=false"}
	deployMu.Unlock()
	if got := deployGetFlags(); got != "-nostdin=false" {
		t.Error(got)
	}
}

func TestHealLogPath(t *testing.T) {
	if got := healLogPath("/tmp/minimega/", "n1.x:22"); got != "/tmp/minimega/heal_n1_x_22.log" {
		t.Error(got)
	}
}

func TestHealBadTarget(t *testing.T) {
	calls := fakeRunner(t, "", nil)
	ctx := context.Background()
	for _, c := range [][2]string{{"", "-oProxyCommand=x"}, {"-x", "h"}, {"", "a b"}, {"", ""}} {
		if deployCopyCtx(ctx, c[1], c[0], "/m") == nil ||
			deployRunCtx(ctx, c[1], c[0], "/m", false, nil, deploySettings{}) == nil {
			t.Errorf("accepted %q", c)
		}
		if _, err := healSSHOutput(ctx, c[1], c[0], "x"); err == nil {
			t.Errorf("accepted %q", c)
		}
	}
	if len(*calls) != 0 {
		t.Error(*calls)
	}
}

func TestManualArgv(t *testing.T) {
	calls := fakeRunner(t, "", nil)
	bin := fmt.Sprintf("/proc/%v/exe", os.Getpid())

	if errs := deployCopy([]string{"h1"}, "root", "/tmp/m"); len(errs) != 0 {
		t.Fatal(errs)
	}
	deployCopy([]string{"h2"}, "", "/tmp/m")

	deployFlags = []string{"-a=1"}
	defer func() { deployFlags = nil }()
	flags := "-a=1 -nostdin=true"
	deployRun([]string{"h1"}, "root", "/tmp/m", false)
	deployRun([]string{"h2"}, "", "/tmp/m", true)
	want := [][]string{
		{"scp", "-B", "-o", "StrictHostKeyChecking=no", bin, "root@h1:/tmp/m"},
		{"scp", "-B", "-o", "StrictHostKeyChecking=no", bin, "h2:/tmp/m"},
		{"ssh", "-o", "StrictHostKeyChecking=no", "root@h1", "nohup /tmp/m " + flags + " > /dev/null 2>/dev/null &"},
		{"ssh", "-o", "StrictHostKeyChecking=no", "h2", "sudo -b nohup /tmp/m " + flags + " > /dev/null 2> /dev/null &"},
	}
	for i, w := range want {
		if !reflect.DeepEqual((*calls)[i].args, w) {
			t.Errorf("call %d: got %v want %v", i, (*calls)[i].args, w)
		}
		if (*calls)[i].deadline {
			t.Errorf("call %d: manual path has a deadline", i)
		}
	}
}

func TestHealErrorAndDeadline(t *testing.T) {
	fakeRunner(t, "boom\n", fmt.Errorf("exit 255"))
	// The error carries the exit error only, never the ssh output.
	if err := deployCopyCtx(context.Background(), "h", "", "/m"); err == nil || err.Error() != "exit 255" {
		t.Error(err)
	}
	if err := deployRunCtx(context.Background(), "h", "", "/m", false, nil, deploySettings{}); err == nil || err.Error() != "exit 255" {
		t.Error(err)
	}
	if _, err := healSSHOutput(context.Background(), "h", "", "x"); err == nil || err.Error() != "exit 255" {
		t.Error(err)
	}

	old, oldT := sshRunner, healTimeout
	defer func() { sshRunner, healTimeout = old, oldT }()
	healTimeout = 20 * time.Millisecond
	sshRunner = func(ctx context.Context, args ...string) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	start := time.Now()
	_, err := healSSHOutput(context.Background(), "h", "", "x")
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") || time.Since(start) > 2*time.Second {
		t.Error(err, time.Since(start))
	}

	// A parent deadline far away does not lift the heal timeout.
	parent, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	start = time.Now()
	_, err = healSSHOutput(parent, "h", "", "x")
	if err == nil || time.Since(start) > 2*time.Second {
		t.Error(err, time.Since(start))
	}

	// A cancelled parent stops the call at once.
	healTimeout = time.Hour
	parent, cancel2 := context.WithCancel(context.Background())
	cancel2()
	start = time.Now()
	_, err = healSSHOutput(parent, "h", "", "x")
	if err == nil || time.Since(start) > 2*time.Second {
		t.Error(err, time.Since(start))
	}
}
