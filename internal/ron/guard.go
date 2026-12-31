// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/minitunnel"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// Limits on what a cc client can send. Sizes are in bytes.
const (
	// MaxMessageSize is the largest encoded message. It is this large for
	// older miniccc clients, which send all of their queued responses in one
	// message.
	MaxMessageSize = 256 << 20

	// MaxQueuedResponses is the total encoded size of the client updates,
	// across all clients, that can wait for the response handler.
	MaxQueuedResponses = 64 << 20

	// WriteTimeout is how long a write to a client can take before the client
	// is disconnected.
	WriteTimeout = 30 * time.Second

	// MaxFileChunk is the most data in one file message.
	MaxFileChunk = 2 * PART_SIZE

	// A client can't add a tag once its VM has MaxVMTags tags, or set one
	// that would bring the VM's tags (keys plus values) over MaxVMTagBytes.
	MaxVMTags     = 1024
	MaxVMTagBytes = 1 << 20

	// MaxBoundConns is how many connections can be open on one
	// ListenUnixBound listener.
	MaxBoundConns = 4
)

const (
	maxNameLen  = 4096
	maxFieldLen = 256
	maxErrorLog = 256

	refuseLogInterval = time.Minute
)

var (
	errInvalidMessage  = errors.New("invalid client message")
	errMessageTooLarge = errors.New("client message too large")
)

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func invalidf(format string, arg ...interface{}) error {
	return fmt.Errorf("%w: %v", errInvalidMessage, fmt.Sprintf(format, arg...))
}

// writeTimeout is atomic because tests change it while goroutines from other
// tests may still be writing to clients.
var writeTimeout = newDuration(WriteTimeout)

func newDuration(d time.Duration) *atomic.Int64 {
	v := new(atomic.Int64)
	v.Store(int64(d))

	return v
}

// limitReader returns errMessageTooLarge when more than limit bytes are read
// between two calls to reset.
type limitReader struct {
	r     io.Reader
	limit int64
	n     int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, errMessageTooLarge
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}

	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}

// size returns the bytes read since the last reset.
func (l *limitReader) size() int64 {
	return l.limit - l.n
}

func (l *limitReader) reset() {
	l.n = l.limit
}

type rateLimiter struct {
	mu   sync.Mutex
	last map[string]time.Time
}

var refusals rateLimiter

func (r *rateLimiter) allow(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	if t, ok := r.last[key]; ok && now.Sub(t) < refuseLogInterval {
		return false
	}

	if r.last == nil {
		r.last = make(map[string]time.Time)
	} else if len(r.last) > 4096 {
		for k, t := range r.last {
			if now.Sub(t) >= refuseLogInterval {
				delete(r.last, k)
			}
		}
	}

	r.last[key] = now
	return true
}

// warnLimited logs a warning for key at most once per refuseLogInterval.
func warnLimited(key, format string, arg ...interface{}) {
	if refusals.allow(key) {
		log.Warn(format, arg...)
	}
}

// recoverConn must be deferred directly.
func recoverConn(what string, conn io.Closer) {
	if r := recover(); r != nil {
		log.Error("%v: recovered from panic: %v\n%s", what, r, debug.Stack())
		if conn != nil {
			conn.Close()
		}
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

func validField(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

// validToken reports whether u is safe to use as one path element.
func validToken(u string) bool {
	if u == "" || len(u) > 128 || u == "." || u == ".." {
		return false
	}
	for _, r := range u {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

func validFileName(name string) bool {
	return len(name) <= maxNameLen && !strings.ContainsRune(name, 0) && filepath.IsLocal(name) && filepath.Clean(name) != "."
}

// ValidPipeName reports whether the server accepts name as a pipe name from a
// client.
func ValidPipeName(name string) bool {
	return name != "" && validField(name, maxFieldLen)
}

// ValidTag reports whether the server accepts the tag from a client.
func ValidTag(k, v string) bool {
	return validField(k, len(k)) && !strings.ContainsRune(v, 0)
}

// validateClient checks the client-supplied fields of cl, except the UUID.
func validateClient(cl *Client) error {
	if cl == nil {
		return invalidf("missing client")
	}

	for name, v := range map[string]string{
		"hostname": cl.Hostname,
		"arch":     cl.Arch,
		"os":       cl.OS,
		"version":  cl.Version,
		"sha256":   cl.SHA256,
	} {
		if !validField(v, maxFieldLen) {
			return invalidf("%v %q", name, truncate(v, maxErrorLog))
		}
	}

	for _, v := range append(append([]string{}, cl.IPs...), cl.MACs...) {
		if !validField(v, maxFieldLen) {
			return invalidf("address %q", truncate(v, maxErrorLog))
		}
	}

	for _, v := range cl.Capabilities {
		if !validField(v, maxFieldLen) {
			return invalidf("capability %q", truncate(v, maxErrorLog))
		}
	}

	for pid, p := range cl.Processes {
		if p == nil {
			return invalidf("empty process %d", pid)
		}
	}

	for k, v := range cl.Tags {
		if !ValidTag(k, v) {
			return invalidf("tag %q", truncate(k, maxErrorLog))
		}
	}

	for _, r := range cl.Responses {
		if r == nil || r.ID < 0 {
			return invalidf("empty response or negative ID")
		}
	}

	return nil
}

func uuidMatches(claimed, expected string) bool {
	if strings.EqualFold(claimed, expected) {
		return true
	}

	return uuidRE.MatchString(claimed) && strings.EqualFold(unmangle(claimed), expected)
}

func tunnelPolicy(uuid string) minitunnel.Policy {
	return minitunnel.Policy{
		MaxMessage: MaxMessageSize,
		OnRefuse: func(reason string) {
			warnLimited(uuid+":tunnel", "cc client %v: %v", uuid, reason)
		},
	}
}
