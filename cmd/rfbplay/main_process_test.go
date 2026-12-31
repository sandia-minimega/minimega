// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	// mainEnv makes TestMainHelper run main in place of the tests.
	mainEnv = "MM_TEST_MAIN"
	// ffmpegEnv makes TestFFmpegHelper take the place of ffmpeg.
	ffmpegEnv = "MM_TEST_FFMPEG"
)

// helperArgs returns the arguments after "--".
func helperArgs() []string {
	return os.Args[slices.Index(os.Args, "--")+1:]
}

// TestMainHelper is the process that mainProcess returns: main with the
// arguments after "--". In a normal run it does nothing.
func TestMainHelper(t *testing.T) {
	if os.Getenv(mainEnv) != "1" {
		return
	}

	os.Args = append([]string{"rfbplay"}, helperArgs()...)
	main()
	os.Exit(0)
}

// TestFFmpegHelper is an ffmpeg that copies its input to its output, with the
// content type in the first line. In a normal run it does nothing.
func TestFFmpegHelper(t *testing.T) {
	if os.Getenv(ffmpegEnv) != "1" {
		return
	}

	args := helperArgs()
	if want := []string{"-f", "mjpeg", "-r", "10", "-i"}; len(args) != 7 || !slices.Equal(args[:5], want) {
		t.Fatalf("arguments %q, want %q, the input, and the output", args, want)
	}
	resp, err := http.Get(args[5])
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(args[6], append([]byte(resp.Header.Get("Content-Type")+"\n"), body...), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

// mainProcess returns a process, not started, that runs rfbplay with args.
func mainProcess(args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestMainHelper$", "--"}, args...)...)
	// the race detector waits 1 s at the end of a process
	cmd.Env = append(os.Environ(), mainEnv+"=1", "GORACE=atexit_sleep_ms=0")
	if dir := flag.Lookup("test.gocoverdir").Value.String(); dir != "" {
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+dir)
	}
	return cmd
}

// fakeFFmpeg puts a shell script with the name ffmpeg first on PATH.
func fakeFFmpeg(t *testing.T, script string) {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// slowLog is a log file that takes some time for the last line of ffmpeg.
type slowLog struct{ bytes.Buffer }

func (l *slowLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("No such file")) {
		time.Sleep(50 * time.Millisecond)
	}
	return l.Buffer.Write(p)
}

// Bug: an error of ffmpeg was only "exit status 1", and the last lines of its output
// could be missing from the log.
func TestTranscodeError(t *testing.T) {
	var logged slowLog
	log.AddLogger(t.Name(), &logged, log.INFO, false)
	defer log.DelLogger(t.Name())

	fakeFFmpeg(t, `i=0
while [ $i -lt 1000 ]; do i=$((i+1)); echo "line $i"; done
printf 'frame=1\rframe=2\rbad.mp4: No such file or directory\n' >&2
exit 3
`)
	err := transcode("http://127.0.0.1:1/a.fb", "bad.mp4")
	if want := "ffmpeg: exit status 3: bad.mp4: No such file or directory"; err == nil || err.Error() != want {
		t.Errorf("transcode = %v, want %q", err, want)
	}
	for _, want := range []string{"ffmpeg: line 1\n", "ffmpeg: line 1000\n", "No such file"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the log has no %q when transcode returns", want)
		}
	}

	t.Setenv("PATH", "/nosuch")
	if err := transcode("", ""); err == nil || !strings.Contains(err.Error(), "executable file not found") {
		t.Errorf("without ffmpeg: %v", err)
	}
}

// tail keeps only the last 1024 bytes, because a long transcode has much output.
func TestTail(t *testing.T) {
	var out tail
	for range 2000 {
		io.WriteString(&out, "frame\r")
	}
	io.WriteString(&out, "the end\n")
	if len(out) != 1024 || out.lastLine() != ": the end" {
		t.Errorf("%d bytes with the last line %q, want 1024 and %q", len(out), out.lastLine(), ": the end")
	}
}

// Bug: ffmpeg does not replace a file, and new versions then end with status 0, so rfbplay
// reported success and left the old file.
func TestTranscodeExistingOutput(t *testing.T) {
	fakeFFmpeg(t, "exit 0")
	out := filepath.Join(t.TempDir(), "out.mp4")
	if err := os.WriteFile(out, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{out, "file:" + out} { // ffmpeg removes "file:"
		if err := transcode("http://127.0.0.1:1/a.fb", out); err == nil || err.Error() != out+" already exists" {
			t.Errorf("transcode = %v, want %v already exists", err, out)
		}
	}
	if err := transcode("http://127.0.0.1:1/a.fb", "/dev/null"); err != nil {
		t.Errorf("transcode to a device: %v", err)
	}
}

func TestMainTranscode(t *testing.T) {
	fakeFFmpeg(t, `[ "$1" = -f ] || exit 9
export `+ffmpegEnv+`=1
exec '`+os.Args[0]+`' '-test.run=^TestFFmpegHelper$' -- "$@"
`)
	frame := fbUpdate(rawRect(0, 0, 2, 2, testColor(1)))
	for _, tc := range []struct {
		second []byte // the chunk after the first frame
		status int
		frames int
		stderr string
	}{
		{frame, 0, 2, ""},
		{frame[:len(frame)-4], 0, 1, ""},
		{[]byte{9}, 1, 1, "out.mp4 has only the recording before this error: unable to decode, found unknown message type 9"},
	} {
		dir := t.TempDir()
		in, out := filepath.Join(dir, "a.fb"), filepath.Join(dir, "out.mp4")
		writeRecording(t, in, chunk{0, frame}, chunk{0, tc.second})

		cmd := mainProcess(in, out)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		cmd.Run()
		if got := cmd.ProcessState.ExitCode(); got != tc.status || !strings.Contains(stderr.String(), tc.stderr) {
			t.Errorf("exit status %d, stderr %q, want %d and %q", got, stderr.String(), tc.status, tc.stderr)
		}
		if tc.status == 0 && strings.Contains(stderr.String(), "ERROR") {
			t.Errorf("status 0 with the error %q", stderr.String())
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		contentType, body, _ := bytes.Cut(b, []byte("\n"))
		if got := frames(t, string(contentType), body); len(got) != tc.frames {
			t.Errorf("%d frames, want %d", len(got), tc.frames)
		}
	}
}

func TestMainErrors(t *testing.T) {
	busy, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	_, port, err := net.SplitHostPort(busy.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()

	for name, tc := range map[string]struct {
		args           []string
		stdout, stderr string
	}{
		"no arguments": {nil, "Usage:\n\trfbplay [OPTION] <input> <output>\n", ""},
		"a file":       {[]string{os.Args[0]}, "Invalid argument: must be an existent directory\n\nUsage:\n", ""},
		"busy port":    {[]string{"-port", port, dir}, "", "bind: address already in use"},
		"no input":     {[]string{filepath.Join(dir, "none.fb"), "out"}, "", "ffmpeg: exit status 1: no recording"},
	} {
		t.Run(name, func(t *testing.T) {
			fakeFFmpeg(t, "echo no recording; exit 1")
			cmd := mainProcess(tc.args...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			cmd.Run()
			if got := cmd.ProcessState.ExitCode(); got != 1 || !strings.HasPrefix(stdout.String(), tc.stdout) || !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("exit status %d, stdout %q, stderr %q, want 1, %q, and %q", got, stdout.String(), stderr.String(), tc.stdout, tc.stderr)
			}
		})
	}
}

func TestMainDirectory(t *testing.T) {
	dir := t.TempDir()
	writeRecording(t, filepath.Join(dir, "a.fb"), chunk{0, fbUpdate(rawRect(0, 0, 2, 2, testColor(1)))})

	// a port that is free now
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, err := net.SplitHostPort(ln.Addr().String())
	ln.Close()
	if err != nil {
		t.Fatal(err)
	}

	cmd := mainProcess("-port", port, dir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})

	client := &http.Client{Timeout: testTimeout, Transport: &http.Transport{DisableKeepAlives: true}}
	var resp *http.Response
	polltest.Until(t, "rfbplay listens", func() bool {
		resp, err = client.Get("http://127.0.0.1:" + port + "/a.fb")
		return err == nil
	})
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got := frames(t, resp.Header.Get("Content-Type"), body); len(got) != 1 {
		t.Errorf("%d frames, want 1", len(got))
	}
}
