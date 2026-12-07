package main

import (
	"net"
	"testing"
)

// The server forgets a UFS session when the link drops, so the agent must drop
// it too, or the next UFS_OPEN is refused.
func TestUfsResetClosesStaleSession(t *testing.T) {
	remote, local := net.Pipe()
	rootFS.running, rootFS.remote, rootFS.local = true, remote, local
	defer func() { rootFS.running = false }()

	ufsReset()

	if rootFS.running {
		t.Fatal("ufs still marked running")
	}
	if _, err := remote.Write([]byte("x")); err == nil {
		t.Fatal("remote end still open")
	}
	if _, err := local.Write([]byte("x")); err == nil {
		t.Fatal("local end still open")
	}
}

func TestUfsResetWhenIdle(t *testing.T) {
	rootFS.running = false
	ufsReset() // must not touch the nil pipes
}
