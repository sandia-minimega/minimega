// Copyright 2019-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package vnc

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// fbRequestInterval is the time between two FramebufferUpdateRequests of an
// fb recording.
const fbRequestInterval = 100 * time.Millisecond

// Recorder keeps track of active recordings.
type Recorder struct {
	mu sync.RWMutex // guards below

	kb map[string]*kbRecorder
	fb map[string]*fbRecorder

	kbStarting map[string]*pendingStart
	fbStarting map[string]*pendingStart
}

type recorder struct {
	*Conn // embed

	file  *os.File
	start time.Time
}

type kbRecorder struct {
	*recorder // embed

	mu       sync.Mutex // guards below and the writes to file
	last     time.Time
	writeErr error // first write error
}

type fbRecorder struct {
	*recorder // embed

	done     chan struct{} // closed by Stop, ends the request loop
	fileDone chan struct{} // closed when the file is closed, ends the request loop
	readDone chan struct{} // closed when the reader goroutine ends
	readErr  error         // error that the reader gives, valid after readDone

	// stopping is true after a stop, or after the server closed the
	// connection. The file can still be open. Guarded by Recorder.mu.
	stopping bool

	stopOnce sync.Once
	stopErr  error
}

func NewRecorder() *Recorder {
	return &Recorder{
		kb:         make(map[string]*kbRecorder),
		fb:         make(map[string]*fbRecorder),
		kbStarting: make(map[string]*pendingStart),
		fbStarting: make(map[string]*pendingStart),
	}
}

// recordingFiles has the file of each recording, with the kind and the id of the
// recording. Each namespace has a Recorder, and they share it.
var (
	recordingFilesLock sync.Mutex
	recordingFiles     = map[*os.File]string{}
)

// newRecorder creates filename for a recording of c with the name "<kind>
// recording of <id>". It closes c if that fails, or if a recording still writes
// to filename.
func newRecorder(c *Conn, name, filename string) (*recorder, error) {
	f, err := createFile(name, filename)
	if err != nil {
		c.Close()
		return nil, err
	}

	return &recorder{
		Conn:  c,
		file:  f,
		start: time.Now(),
	}, nil
}

// createFile creates filename for the recording name. Only a device, such as
// /dev/null, can have more than one recording.
func createFile(name, filename string) (*os.File, error) {
	recordingFilesLock.Lock()
	defer recordingFilesLock.Unlock()

	info, statErr := os.Stat(filename)
	for f, other := range recordingFiles {
		open, err := f.Stat()
		if err != nil {
			// the recording ended, and closed the file
			delete(recordingFiles, f)
		} else if statErr == nil && info.Mode()&os.ModeDevice == 0 && os.SameFile(info, open) {
			return nil, fmt.Errorf("the %v still writes to %v", other, filename)
		}
	}

	f, err := os.Create(filename)
	if err != nil {
		return nil, err
	}
	recordingFiles[f] = name

	return f, nil
}

// close closes the connection and then the file. It closes both, even if
// the first Close fails.
func (r *recorder) close() error {
	var errs []error

	if r.Conn != nil {
		if err := r.Conn.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close vnc connection: %v", err))
		}
	}

	if r.file != nil {
		if err := r.file.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close %v: %v", r.file.Name(), err))
		}
	}

	return errors.Join(errs...)
}

func (r *Recorder) RecordKB(id, rhost, filename string) error {
	running := func() bool { return r.kb[id] != nil }

	return r.record("kb", id, rhost, r.kbStarting, running, func(c *Conn) error {
		rc, err := newRecorder(c, "kb recording of "+id, filename)
		if err != nil {
			return err
		}

		r.kb[id] = &kbRecorder{
			recorder: rc,
			last:     time.Now(),
		}

		return nil
	})
}

func (r *Recorder) RecordFB(id, rhost, filename string) error {
	running := func() bool { return r.fb[id] != nil }

	return r.record("fb", id, rhost, r.fbStarting, running, func(c *Conn) error {
		rc, err := newRecorder(c, "fb recording of "+id, filename)
		if err != nil {
			return err
		}

		fb := &fbRecorder{
			recorder: rc,
			done:     make(chan struct{}),
			fileDone: make(chan struct{}),
			readDone: make(chan struct{}),
		}
		r.fb[id] = fb

		go r.readFB(id, fb)
		go fb.request()

		return nil
	})
}

// record dials rhost and calls start with the connection. It dials without
// r.mu, so that a slow dial does not block the other calls. During the dial, a
// pending start in starting refuses other recordings of the same kind and id,
// and a stop cancels it. record calls running and start with r.mu held. LOCK:
// Assumes r.mu is not held.
func (r *Recorder) record(kind, id, rhost string, starting map[string]*pendingStart, running func() bool, start func(*Conn) error) error {
	r.mu.Lock()
	if running() || starting[id] != nil {
		r.mu.Unlock()
		return fmt.Errorf("%v recording for %v already running", kind, id)
	}
	pending := &pendingStart{}
	starting[id] = pending
	r.mu.Unlock()

	c, err := Dial(rhost)

	r.mu.Lock()
	defer r.mu.Unlock()

	if starting[id] == pending {
		delete(starting, id)
	}

	if err != nil {
		return err
	}

	if pending.cancelled {
		c.Close()
		return fmt.Errorf("%v recording for %v stopped before it started", kind, id)
	}

	return start(c)
}

// Route records a message for the correct recording based on the VM
func (r *Recorder) Route(id string, msg ClientMessage) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if r, ok := r.kb[id]; ok {
		r.Record(msg)
	}
}

// StopKB stops the kb recording of id. It always removes the recording, and
// returns the first write error and the errors from the Close calls. A
// recording that dials does not start.
func (r *Recorder) StopKB(id string) error {
	r.mu.Lock()
	cancelled := cancelStart(r.kbStarting, id)
	kb, ok := r.kb[id]
	delete(r.kb, id)
	r.mu.Unlock()

	if ok {
		return kb.Stop()
	}
	if cancelled {
		return nil
	}

	return fmt.Errorf("kb recording %v not found", id)
}

// StopFB stops the fb recording of id. It always removes the recording, and
// returns the errors from the Close calls. A recording that dials does not
// start.
func (r *Recorder) StopFB(id string) error {
	r.mu.Lock()
	cancelled := cancelStart(r.fbStarting, id)
	fb, ok := r.fb[id]
	if ok {
		fb.stopping = true
	}
	r.mu.Unlock()

	if ok {
		return r.finishFB(id, fb)
	}
	if cancelled {
		return nil
	}

	return fmt.Errorf("fb recording %v not found", id)
}

// finishFB stops fb, and then removes it. It waits for the last writes to the
// file without r.mu, so that a slow file does not block the other calls. Until
// then fb stays in r.fb, so that each other stop also waits. LOCK: Assumes
// r.mu is not held.
func (r *Recorder) finishFB(id string, fb *fbRecorder) error {
	err := fb.Stop()

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.fb[id] == fb {
		delete(r.fb, id)
	}

	return err
}

// StopVM stops the kb and fb recordings of id, if there are any. Use it when
// the VM is killed or flushed.
func (r *Recorder) StopVM(id string) error {
	r.mu.Lock()
	cancelStart(r.kbStarting, id)
	cancelStart(r.fbStarting, id)
	kb, okKB := r.kb[id]
	delete(r.kb, id)
	fb, okFB := r.fb[id]
	if okFB {
		fb.stopping = true
	}
	r.mu.Unlock()

	var errs []error

	if okKB {
		log.Debug("stopping kb recording for %v", id)
		errs = append(errs, kb.Stop())
	}

	if okFB {
		log.Debug("stopping fb recording for %v", id)
		errs = append(errs, r.finishFB(id, fb))
	}

	return errors.Join(errs...)
}

// Clear stops all recordings
func (r *Recorder) Clear() {
	r.mu.Lock()
	for id := range r.kbStarting {
		cancelStart(r.kbStarting, id)
	}
	for id := range r.fbStarting {
		cancelStart(r.fbStarting, id)
	}
	kbs, fbs := r.kb, maps.Clone(r.fb)
	r.kb = make(map[string]*kbRecorder)
	for _, fb := range fbs {
		fb.stopping = true
	}
	r.mu.Unlock()

	for k, kb := range kbs {
		log.Debug("stopping kb recording for %v", k)
		if err := kb.Stop(); err != nil {
			log.Error("%v", err)
		}
	}

	for k, fb := range fbs {
		log.Debug("stopping fb recording for %v", k)
		if err := r.finishFB(k, fb); err != nil {
			log.Error("%v", err)
		}
	}
}

func (r *Recorder) Info() [][]string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	res := [][]string{}

	for id, kb := range r.kb {
		res = append(res, []string{
			id,
			"record kb",
			time.Since(kb.start).String(),
			kb.file.Name(),
		})
	}

	for id, fb := range r.fb {
		res = append(res, []string{
			id,
			"record fb",
			time.Since(fb.start).String(),
			fb.file.Name(),
		})
	}

	return res
}

// Stop closes the connection and the file. It returns the first write error
// and the errors from the Close calls.
func (kb *kbRecorder) Stop() error {
	kb.mu.Lock()
	defer kb.mu.Unlock()

	return errors.Join(kb.writeErr, kb.close())
}

// Record records a client-to-server message in plaintext
func (kb *kbRecorder) Record(msg ClientMessage) {
	var e fmt.Stringer

	switch msg := msg.(type) {
	case *SetPixelFormat, *SetEncodings, *FramebufferUpdateRequest,
		*ClientCutText, *ExtendedClientCutText, *EnableContinuousUpdates,
		*ClientFence, *XVPMessage, *SetDesktopSize, *QEMUAudioMessage:
		// Not recorded
		return
	case *KeyEvent:
		e = msg
	case *QEMUExtendedKeyEvent:
		e = msg.KeyEvent()
	case *PointerEvent:
		e = &kbPointerEvent{Mask: uint16(msg.ButtonMask), XPosition: msg.XPosition, YPosition: msg.YPosition}
	case *ExtendedPointerEvent:
		e = &kbPointerEvent{Mask: msg.Mask(), XPosition: msg.XPosition, YPosition: msg.YPosition}
	default:
		log.Info("unexpected client-to-server message: %#v", msg)
		return
	}

	if ke, ok := e.(*KeyEvent); ok && ke.Key == 0 {
		log.Debug("skip KeyEvent with keysym 0")
		return
	}

	kb.mu.Lock()
	defer kb.mu.Unlock()

	now := time.Now()
	if _, err := fmt.Fprintf(kb.file, "%d:%s\n", now.Sub(kb.last).Nanoseconds(), e); err != nil {
		log.Error("unable to write kb recording %v: %v", kb.file.Name(), err)
		if kb.writeErr == nil {
			kb.writeErr = err
		}
	}
	kb.last = now
}

// Stop ends the request loop, closes the connection, and waits for the
// reader goroutine to close the file. It returns the errors from the Close
// calls and from the writes to the file.
func (fb *fbRecorder) Stop() error {
	fb.stopOnce.Do(func() {
		close(fb.done)

		var errs []error
		// the reader closes the connection when the server closed it
		if err := fb.Conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, fmt.Errorf("close vnc connection: %v", err))
		}

		<-fb.readDone
		fb.stopErr = errors.Join(append(errs, fb.readErr)...)
	})

	return fb.stopErr
}

// readFB copies the server bytes to the file of fb, and closes the file at the
// end of the connection or at the first write error. When the server closes the
// connection, readFB logs the cause and removes fb. LOCK: Assumes r.mu is not
// held.
func (r *Recorder) readFB(id string, fb *fbRecorder) {
	defer close(fb.readDone)

	writer := gzip.NewWriter(fb.file)
	readErr, writeErr := fb.copyChunks(writer)

	var serverClosed bool
	if writeErr != nil {
		writeErr = fmt.Errorf("write %v: %v", fb.file.Name(), writeErr)
		fb.readErr = errors.Join(writeErr, fb.closeFile(writer))

		// a stop returns the write error, so keep fb until the connection ends
		if _, readErr = io.Copy(io.Discard, fb.Conn); readErr == nil {
			readErr = io.EOF
		}
		serverClosed = r.endFB(fb)
	} else {
		serverClosed = r.endFB(fb)
		fb.readErr = fb.closeFile(writer)
	}
	log.Debug("fb response read failed: %v", readErr)

	if !serverClosed {
		return
	}

	cause := fmt.Sprintf("the VNC server closed the connection: %v", readErr)
	if fb.readErr != nil {
		cause += "; " + strings.ReplaceAll(fb.readErr.Error(), "\n", "; ")
	}
	log.Warn("fb recording of %v to %v ended: %v", id, fb.file.Name(), cause)

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.fb[id] == fb {
		delete(r.fb, id)
	}
}

// endFB marks fb as stopping after its connection ended. It returns false when
// a stop ended the connection. If not, it closes the connection. LOCK: Assumes
// r.mu is not held.
func (r *Recorder) endFB(fb *fbRecorder) bool {
	r.mu.Lock()
	stopped := fb.stopping
	fb.stopping = true
	r.mu.Unlock()

	if stopped {
		return false
	}

	if err := fb.Conn.Close(); err != nil {
		log.Debug("close vnc connection: %v", err)
	}

	return true
}

// closeFile writes the end of the gzip stream and closes the file.
func (fb *fbRecorder) closeFile(writer *gzip.Writer) error {
	defer close(fb.fileDone)

	var errs []error
	if err := writer.Close(); err != nil {
		errs = append(errs, fmt.Errorf("write %v: %v", fb.file.Name(), err))
	}
	if err := fb.file.Close(); err != nil {
		errs = append(errs, fmt.Errorf("close %v: %v", fb.file.Name(), err))
	}

	return errors.Join(errs...)
}

// copyChunks copies the server bytes to w in chunks until a read or a write
// fails.
func (fb *fbRecorder) copyChunks(w io.Writer) (readErr, writeErr error) {
	prev := time.Now()
	buf := make([]byte, 4096)

	for readErr == nil && writeErr == nil {
		var n int
		n, readErr = fb.Conn.Read(buf)
		if n > 0 {
			offset := time.Since(prev).Nanoseconds()
			prev = time.Now()

			writeErr = fb.writeChunk(w, offset, buf[:n])
		}
	}

	return readErr, writeErr
}

func (fb *fbRecorder) writeChunk(w io.Writer, offset int64, b []byte) error {
	if _, err := fmt.Fprintf(w, "%d %d\r\n", offset, len(b)); err != nil {
		return err
	}
	if _, err := w.Write(b); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\r\n")
	return err
}

// request asks for the whole screen every fbRequestInterval until Stop or the
// end of the file. QEMU clamps the rectangle to the current screen size, so
// the frames follow a guest resize.
func (fb *fbRecorder) request() {
	req := &FramebufferUpdateRequest{Width: 0xffff, Height: 0xffff}

	ticker := time.NewTicker(fbRequestInterval)
	defer ticker.Stop()

	for {
		if err := req.Write(fb.Conn); err != nil {
			log.Debug("fb update request failed: %v", err)
			return
		}

		select {
		case <-fb.done:
			return
		case <-fb.fileDone:
			return
		case <-ticker.C:
		}
	}
}
