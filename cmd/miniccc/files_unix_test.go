//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Opening a FIFO waits for a writer and nothing can stop that. The agent must
// refuse the destination before it opens it.
func TestRecvFilesRefusesFIFO(t *testing.T) {
	dir, wrote := setupFiles(t)
	os.MkdirAll(dir, 0770)
	if err := syscall.Mkfifo(filepath.Join(dir, "a"), 0600); err != nil {
		t.Fatal(err)
	}

	err := recv(t, []string{"a"}, make(chan struct{}))
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("unexpected error: %v", err)
	}
	select {
	case <-wrote:
		t.Fatal("recvFiles sent a request for a FIFO")
	default:
	}
}
