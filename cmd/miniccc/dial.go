package main

import (
	"encoding/gob"
	"fmt"
	"io"
	"net"
	"net/netip"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Retry to connect forever: in many guests nothing restarts the agent. After
// Retries tries (two hours), wait longRetryInterval between tries.
var (
	Retries           = 480
	RetryInterval     = 15 * time.Second
	longRetryInterval = time.Minute
)

// With the longer wait, dial logs every 60th try: one per hour.
const longRetryLog = 60

// dialLimit is the number of tries after which dial gives up, or 0 for no limit.
var dialLimit int

// netDial is net.Dial; tests replace it.
var netDial = net.Dial

var errTimeout = fmt.Errorf("timeout waiting for function")

func dial() error {
	client.Lock()
	defer client.Unlock()

	for try := 1; ; try++ {
		err := dialServer()
		if err == nil {
			setWriter(client.conn)
			client.dec = gob.NewDecoder(client.conn)
			return nil
		}

		wait, extra := RetryInterval, try-Retries
		if extra > 0 {
			wait = longRetryInterval
		}
		if extra <= 0 || extra%longRetryLog == 0 {
			log.Error("%v, try = %v", err, try)
		}
		if try == dialLimit {
			return err
		}

		// -tag and finished commands need the lock while we sleep
		client.Unlock()
		time.Sleep(wait)
		client.Lock()
	}
}

// dialServer connects once and exchanges the magic bytes. Assumes the client
// lock is held.
func dialServer() error {
	var err error

	if *f_serial == "" {
		log.Debug("dial: %v:%v:%v", *f_family, *f_parent, *f_port)

		var addr string
		switch *f_family {
		case "tcp":
			host := *f_parent
			if ip, err := netip.ParseAddr(host); err == nil && ip.Is6() {
				host = "[" + host + "]"
			}
			addr = fmt.Sprintf("%v:%v", host, *f_port)
		case "unix":
			addr = *f_parent
		default:
			log.Fatal("invalid ron dial network family: %v", *f_family)
		}

		client.conn, err = netDial(*f_family, addr)
	} else {
		client.conn, err = dialSerialPort(*f_serial)
	}
	if err != nil {
		return err
	}

	err = exchangeMagic(client.conn, ron.CLIENT_RECONNECT_RATE*time.Second)

	// It's possible that we could have an error after the client connection has
	// been created. For example, when using the serial port, writing the magic
	// `RON` bytes can result in an EOF if the host has been rebooted and the
	// minimega server hasn't cleaned up and reconnected to the virtual serial
	// port yet. In such a case, the connection needs to be closed to avoid a
	// "device busy" error when trying to dial it again.
	if err != nil && client.conn != nil {
		client.conn.Close()
	}

	return err
}

// exchangeMagic writes the magic bytes and reads until the server sends them
// back. It gives up after d. The write is in the time limit too, because a
// server that does not read can block it. The caller then closes conn, and
// that ends a write or read that still blocks.
func exchangeMagic(conn io.ReadWriter, d time.Duration) error {
	return timeout(d, func() error {
		if _, err := io.WriteString(conn, "RON"); err != nil {
			return fmt.Errorf("writing magic bytes to ron: %v", err)
		}

		// read until we see the magic bytes back
		var buf [3]byte
		for string(buf[:]) != "RON" {
			// shift the buffer
			buf[0] = buf[1]
			buf[1] = buf[2]
			// read the next byte
			if _, err := conn.Read(buf[2:]); err != nil {
				return fmt.Errorf("reading magic bytes from ron: %v", err)
			}
		}

		return nil
	})
}

func timeout(d time.Duration, f func() error) error {
	// buffered, so the worker can finish after we stop waiting
	c := make(chan error, 1)

	go func() {
		c <- f()
	}()

	select {
	case err := <-c:
		return err
	case <-time.After(d):
		return errTimeout
	}
}

// dialSerialPort opens the serial port, but gives up after a few seconds.
func dialSerialPort(path string) (io.ReadWriteCloser, error) {
	conn, err := dialWithin(ron.CLIENT_RECONNECT_RATE*time.Second, func() (io.ReadWriteCloser, error) {
		return dialSerial(path)
	})
	if err != nil {
		return nil, fmt.Errorf("dialing serial port: %w", err)
	}

	return conn, nil
}

// dialWithin runs dial and gives up after d. The worker may finish later. It
// owns its connection until then, so we close a connection that arrives after
// the timeout. An open serial device stays busy for the next try.
func dialWithin(d time.Duration, dial func() (io.ReadWriteCloser, error)) (io.ReadWriteCloser, error) {
	type result struct {
		conn io.ReadWriteCloser
		err  error
	}

	c := make(chan result)

	go func() {
		conn, err := dial()
		c <- result{conn, err}
	}()

	select {
	case r := <-c:
		return r.conn, r.err
	case <-time.After(d):
		go func() {
			if r := <-c; r.conn != nil {
				r.conn.Close()
			}
		}()

		return nil, errTimeout
	}
}

// reconnectBackoff is how long to wait before a redial when the server never
// accepted the last connection.
var reconnectBackoff = RetryInterval

// backoffIfRejected waits before a redial if the server closed the connection
// before its first MESSAGE_CLIENT. It does that when it rejects the client, for
// example an unregistered VM. A redial at once would loop at full speed.
func backoffIfRejected(acked bool) {
	if !acked {
		time.Sleep(reconnectBackoff)
	}
}
