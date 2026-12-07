package main

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestDialSerialPort(t *testing.T) {
	// a fifo echoes what we write, which is what the magic bytes need
	path := filepath.Join(t.TempDir(), "serial")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}

	conn, err := dialSerialPort(path)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	conn, err = dialSerialPort(filepath.Join(t.TempDir(), "missing"))
	if err == nil || !strings.Contains(err.Error(), "dialing serial port") {
		t.Fatalf("unexpected error: %v", err)
	}
	if conn != nil {
		t.Fatal("conn is not nil on error")
	}
}

// dial must connect to the serial port and set up the encoder.
func TestDialSerial(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serial")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}

	old := *f_serial
	*f_serial = path
	defer func() {
		*f_serial = old
		setEncoder(nil)
		client.conn, client.dec = nil, nil
	}()

	if err := dial(); err != nil {
		t.Fatal(err)
	}
	if client.conn == nil || client.dec == nil {
		t.Fatal("dial did not set up the connection")
	}
	client.conn.Close()
}
