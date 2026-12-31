// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// transcode runs ffmpeg to transcode the MJPEG stream at the URL src to the
// file out. It does not overwrite an existing file.
func transcode(src, out string) error {
	// ffmpeg also accepts a file as a file: URL
	if fi, err := os.Stat(strings.TrimPrefix(out, "file:")); err == nil && fi.Mode().IsRegular() {
		return fmt.Errorf("%v already exists", out)
	}

	p := "ffmpeg"

	var args []string
	args = append(args, "-f")
	args = append(args, "mjpeg")
	args = append(args, "-r")
	args = append(args, "10") // minimega uses 10 frames per second
	args = append(args, "-i")
	args = append(args, src)
	args = append(args, out)

	log.Debugln("args:", args)

	r, w := io.Pipe()
	logged := log.LogAll(r, log.INFO, "ffmpeg")
	defer func() {
		w.Close()
		<-logged
	}()

	var output tail
	cmd := exec.Command(p, args...)
	cmd.Stdout = io.MultiWriter(w, &output)
	cmd.Stderr = cmd.Stdout

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg: %w%v", err, output.lastLine())
	}
	return nil
}

// tail keeps the last bytes that are written to it.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	*t = append(*t, p...)
	*t = (*t)[max(0, len(*t)-1024):]
	return len(p), nil
}

// lastLine returns ": " plus the last non-empty line, or "".
func (t tail) lastLine() string {
	lines := strings.FieldsFunc(string(t), func(r rune) bool { return r == '\n' || r == '\r' })
	if len(lines) == 0 {
		return ""
	}
	return ": " + lines[len(lines)-1]
}
