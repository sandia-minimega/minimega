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
	"os"
	"slices"
	"sync"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	// fbRequestInterval is the time between two FramebufferUpdateRequests of
	// an fb recording.
	fbRequestInterval = 100 * time.Millisecond

	// fbKeyFrameInterval is the time between two requests for the full screen.
	// The requests between them ask only for the changes.
	fbKeyFrameInterval = 10 * time.Second

	// fbChunkSize is the size of the largest chunk of an fb recording.
	fbChunkSize = 4096

	// fbStopGrace is the time that the reader waits for a stop after the
	// connection ends, because the VM exit hook calls StopVM a moment after
	// QEMU closes the connection.
	fbStopGrace = 2 * time.Second
)

// recState is the state of a recording.
type recState int

const (
	recRunning recState = iota
	recPaused
	recFull      // the file reached its size limit and is closed
	recConnEnded // the recording ended by itself and the file is closed
)

// Recorder keeps track of active recordings.
type Recorder struct {
	stopGrace time.Duration // fbStopGrace. Tests change it before RecordFB.

	mu sync.RWMutex // guards below

	kb map[string]*kbRecorder
	fb map[string]*fbRecorder

	// fbMu also guards each write to fb, so that expectStop can read fb
	// without mu. Take it after mu.
	fbMu sync.Mutex
}

type recorder struct {
	*Conn // embed

	file *os.File

	mu       sync.Mutex // guards below, and the writes to file of a kbRecorder
	state    recState
	start    time.Time
	last     time.Time // time of the last event or update in file
	pausedAt time.Time // time of the last pause
}

type kbRecorder struct {
	*recorder // embed

	// guarded by mu
	down    map[uint32]int // keysym of each key that is down, with the number of its press
	presses int
	pointer kbPointerEvent // last pointer event in file
}

type fbRecorder struct {
	*recorder // embed

	maxSize   int64        // file size that ends the recording, or 0
	closeConn func() error // closes the connection one time

	stopping chan struct{} // closed by expectStop
	done     chan struct{} // closed by Stop, ends the request loop
	readDone chan struct{} // closed when the reader goroutine ends
	readErr  error         // error that the reader gives, valid after readDone

	keyFrame  time.Time // time of the last request for the full screen, guarded by mu
	endState  recState  // recFull or recConnEnded when the reader has ended, guarded by mu
	resize    []byte    // DesktopSize rectangle that arrived during a pause, used only by read
	stopGrace time.Duration

	stoppingOnce sync.Once
	stopOnce     sync.Once
	stopErr      error
}

func NewRecorder() *Recorder {
	return &Recorder{
		stopGrace: fbStopGrace,
		kb:        make(map[string]*kbRecorder),
		fb:        make(map[string]*fbRecorder),
	}
}

func newRecorder(rhost, filename string) (*recorder, error) {
	c, err := Dial(rhost)
	if err != nil {
		return nil, err
	}

	f, err := os.Create(filename)
	if err != nil {
		c.Close()
		return nil, err
	}

	now := time.Now()

	return &recorder{
		Conn:  c,
		file:  f,
		start: now,
		last:  now,
	}, nil
}

// mark makes now the time of the last event or update in the file. It returns
// the time since the previous one. Call it with mu held.
func (r *recorder) mark(now time.Time) time.Duration {
	d := now.Sub(r.last)
	r.last = now
	return d
}

// pause pauses a running recording. Call it with mu held.
func (r *recorder) pause(now time.Time) {
	r.state, r.pausedAt = recPaused, now
}

// resume continues a paused recording. It moves start and last forward, so
// that the file and the list leave the paused time out. Call it with mu held.
func (r *recorder) resume(now time.Time) {
	d := now.Sub(r.pausedAt)
	r.start, r.last = r.start.Add(d), r.last.Add(d)
	r.state = recRunning
}

// stateError returns the error for a pause or a continue that the recording
// refuses in state s.
func stateError(kind, id string, s recState) error {
	switch s {
	case recPaused:
		return fmt.Errorf("%v recording for %v already paused", kind, id)
	case recFull:
		return fmt.Errorf("%v recording for %v is full", kind, id)
	case recConnEnded:
		return fmt.Errorf("%v recording for %v has ended", kind, id)
	}

	return fmt.Errorf("%v recording for %v is not paused", kind, id)
}

// status returns the time column of the recording in the vnc list. The
// duration leaves the pauses out.
func (r *recorder) status() string {
	r.mu.Lock()
	defer r.mu.Unlock()

	switch r.state {
	case recPaused:
		return "PAUSED"
	case recFull:
		return "FULL"
	case recConnEnded:
		return "ENDED"
	}

	return time.Since(r.start).String()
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
	r.mu.Lock()
	defer r.mu.Unlock()

	// is this ID already being recorded?
	if _, ok := r.kb[id]; ok {
		return fmt.Errorf("kb recording for %v already running", id)
	}

	rc, err := newRecorder(rhost, filename)
	if err != nil {
		return err
	}

	r.kb[id] = &kbRecorder{recorder: rc, down: make(map[uint32]int)}

	return nil
}

// RecordFB records the screen of id into filename. When the file reaches
// maxSize bytes, the recording ends as full and stays in the list until
// StopFB. 0 sets no limit.
func (r *Recorder) RecordFB(id, rhost, filename string, maxSize int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	// is this vm already being recorded?
	if _, ok := r.fb[id]; ok {
		return fmt.Errorf("fb recording for %v already running", id)
	}

	rc, err := newRecorder(rhost, filename)
	if err != nil {
		return err
	}

	fb := &fbRecorder{
		recorder:  rc,
		maxSize:   maxSize,
		closeConn: sync.OnceValue(rc.Conn.Close),
		stopping:  make(chan struct{}),
		done:      make(chan struct{}),
		readDone:  make(chan struct{}),
		stopGrace: r.stopGrace,
	}

	r.fbMu.Lock()
	r.fb[id] = fb
	r.fbMu.Unlock()

	go fb.read()
	go fb.request()

	return nil
}

// Route records a message for the correct recording based on the VM
func (r *Recorder) Route(id string, msg ClientMessage) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if r, ok := r.kb[id]; ok {
		r.Record(msg)
	}
}

// Disconnect tells the kb recording of id that a VNC client of the VM
// disconnected. QEMU then releases each key that is down, also a key that
// another client pressed.
func (r *Recorder) Disconnect(id string) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if kb, ok := r.kb[id]; ok {
		kb.disconnect()
	}
}

// PauseKB pauses the kb recording of id. It writes a release of the mouse
// buttons and of each key that is down. The recording is paused also when that
// write fails.
func (r *Recorder) PauseKB(id string) error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	kb, ok := r.kb[id]
	if !ok {
		return fmt.Errorf("kb recording %v not found", id)
	}

	kb.mu.Lock()
	defer kb.mu.Unlock()

	if kb.state != recRunning {
		return stateError("kb", id, kb.state)
	}

	now := time.Now()
	kb.pause(now)
	return kb.releaseKeys(now)
}

// ContinueKB continues the paused kb recording of id in the same file. It
// writes a press of each key that is down, the oldest press first. The
// recording runs also when that write fails.
func (r *Recorder) ContinueKB(id string) error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	kb, ok := r.kb[id]
	if !ok {
		return fmt.Errorf("kb recording %v not found", id)
	}

	kb.mu.Lock()
	defer kb.mu.Unlock()

	if kb.state != recPaused {
		return stateError("kb", id, kb.state)
	}

	now := time.Now()
	kb.resume(now)
	return kb.writeKeys(now, 1, kb.heldKeys())
}

// PauseFB pauses the fb recording of id. An update whose first byte arrived
// before the pause still goes into the file. It refuses a recording whose
// connection ended, also before the list shows that.
func (r *Recorder) PauseFB(id string) error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	fb, ok := r.fb[id]
	if !ok {
		return fmt.Errorf("fb recording %v not found", id)
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()

	if s := fb.userState(); s != recRunning {
		return stateError("fb", id, s)
	}

	fb.pause(time.Now())
	return nil
}

// ContinueFB continues the paused fb recording of id in the same file. The
// next request asks for the full screen.
func (r *Recorder) ContinueFB(id string) error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	fb, ok := r.fb[id]
	if !ok {
		return fmt.Errorf("fb recording %v not found", id)
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()

	if s := fb.userState(); s != recPaused {
		return stateError("fb", id, s)
	}

	fb.resume(time.Now())
	fb.keyFrame = time.Time{}
	return nil
}

// StopKB stops the kb recording of id. It always removes the recording, and
// returns the errors from the Close calls.
func (r *Recorder) StopKB(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	kb, ok := r.kb[id]
	if !ok {
		return fmt.Errorf("kb recording %v not found", id)
	}

	delete(r.kb, id)
	return kb.Stop()
}

// StopFB stops the fb recording of id. It always removes the recording, and
// returns the errors from the Close calls.
func (r *Recorder) StopFB(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	fb, ok := r.fb[id]
	if !ok {
		return fmt.Errorf("fb recording %v not found", id)
	}

	r.removeFB(id)
	return fb.Stop()
}

// removeFB removes the fb recording of id from the list. Call it with mu held.
func (r *Recorder) removeFB(id string) {
	r.fbMu.Lock()
	defer r.fbMu.Unlock()

	delete(r.fb, id)
}

// expectStop tells the reader of the fb recording of id that a stop comes. It
// does not take mu, which RecordKB and RecordFB hold while they dial.
func (r *Recorder) expectStop(id string) {
	r.fbMu.Lock()
	defer r.fbMu.Unlock()

	if fb, ok := r.fb[id]; ok {
		fb.expectStop()
	}
}

// StopVM stops the kb and fb recordings of id, if there are any. Use it when
// the VM is killed or flushed.
func (r *Recorder) StopVM(id string) error {
	r.expectStop(id)

	r.mu.Lock()
	defer r.mu.Unlock()

	var errs []error

	if kb, ok := r.kb[id]; ok {
		log.Debug("stopping kb recording for %v", id)
		delete(r.kb, id)
		errs = append(errs, kb.Stop())
	}

	if fb, ok := r.fb[id]; ok {
		log.Debug("stopping fb recording for %v", id)
		r.removeFB(id)
		errs = append(errs, fb.Stop())
	}

	return errors.Join(errs...)
}

// Clear stops all recordings
func (r *Recorder) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()

	for k, kb := range r.kb {
		log.Debug("stopping kb recording for %v", k)
		delete(r.kb, k)
		if err := kb.Stop(); err != nil {
			log.Error("%v", err)
		}
	}

	for k, fb := range r.fb {
		log.Debug("stopping fb recording for %v", k)
		r.removeFB(k)
		if err := fb.Stop(); err != nil {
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
			kb.status(),
			kb.file.Name(),
		})
	}

	for id, fb := range r.fb {
		res = append(res, []string{
			id,
			"record fb",
			fb.status(),
			fb.file.Name(),
		})
	}

	return res
}

// Stop closes the connection and the file. For a running recording, it first
// writes a release of the mouse buttons and of each key that is down. It
// closes both also when that write fails.
func (kb *kbRecorder) Stop() error {
	kb.mu.Lock()
	defer kb.mu.Unlock()

	var err error
	if kb.state == recRunning {
		// at the time of the last event, so that a playback does not wait
		err = kb.releaseKeys(kb.last)
	}
	return errors.Join(err, kb.close())
}

// Record records a client-to-server message in plaintext. A paused recording
// does not write it, but keeps track of the keys that are down.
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

	if ke, ok := e.(*KeyEvent); ok {
		kb.track(ke)
	}
	if kb.state != recRunning {
		return
	}
	if pe, ok := e.(*kbPointerEvent); ok {
		kb.pointer = *pe
	}

	if err := kb.write(time.Now(), e); err != nil {
		log.Error("unable to write kb recording %v: %v", kb.file.Name(), err)
	}
}

// write writes e with the time since the last event. Call it with mu held.
func (kb *kbRecorder) write(now time.Time, e fmt.Stringer) error {
	_, err := fmt.Fprintf(kb.file, "%d:%s\n", kb.mark(now).Nanoseconds(), e)
	return err
}

// track keeps the keys that are down, also during a pause. Call it with mu
// held.
func (kb *kbRecorder) track(e *KeyEvent) {
	if e.DownFlag == 0 {
		delete(kb.down, e.Key)
	} else if _, ok := kb.down[e.Key]; !ok {
		kb.presses++
		kb.down[e.Key] = kb.presses
	}
}

// disconnect writes a release of each key that is down, the newest press
// first, and forgets these keys. A paused recording only forgets them.
func (kb *kbRecorder) disconnect() {
	kb.mu.Lock()
	defer kb.mu.Unlock()

	keys := kb.heldKeys()
	clear(kb.down)
	if kb.state != recRunning {
		return
	}

	slices.Reverse(keys)
	if err := kb.writeKeys(time.Now(), 0, keys); err != nil {
		log.Error("kb recording: %v", err)
	}
}

// heldKeys returns the keys that are down, the oldest press first. Call it
// with mu held.
func (kb *kbRecorder) heldKeys() []uint32 {
	return slices.SortedFunc(maps.Keys(kb.down), func(a, b uint32) int {
		return kb.down[a] - kb.down[b]
	})
}

// releaseKeys writes a release of the mouse buttons and then of each key that
// is down, the newest press first, so that a playback leaves no button or key
// down. Call it with mu held.
func (kb *kbRecorder) releaseKeys(now time.Time) error {
	if kb.pointer.Mask != 0 {
		kb.pointer.Mask = 0
		if err := kb.write(now, &kb.pointer); err != nil {
			return fmt.Errorf("write %v: %v", kb.file.Name(), err)
		}
	}

	keys := kb.heldKeys()
	slices.Reverse(keys)
	return kb.writeKeys(now, 0, keys)
}

// writeKeys writes a KeyEvent with downFlag for each of keys. Call it with mu
// held.
func (kb *kbRecorder) writeKeys(now time.Time, downFlag uint8, keys []uint32) error {
	for _, key := range keys {
		if err := kb.write(now, &KeyEvent{DownFlag: downFlag, Key: key}); err != nil {
			return fmt.Errorf("write %v: %v", kb.file.Name(), err)
		}
	}

	return nil
}

// Stop ends the request loop, closes the connection, and waits for the
// reader goroutine to close the file. It returns the errors from the Close
// calls and from the writes to the file.
func (fb *fbRecorder) Stop() error {
	fb.stopOnce.Do(func() {
		fb.expectStop()
		close(fb.done)

		var errs []error
		if err := fb.closeConn(); err != nil {
			errs = append(errs, fmt.Errorf("close vnc connection: %v", err))
		}

		<-fb.readDone
		fb.stopErr = errors.Join(append(errs, fb.readErr)...)
	})

	return fb.stopErr
}

// expectStop makes the reader treat the end of the connection as a stop.
func (fb *fbRecorder) expectStop() {
	fb.stoppingOnce.Do(func() { close(fb.stopping) })
}

// userState returns the state for a pause or a continue. It is the end state
// as soon as the reader has ended, and the list shows that state only when the
// file is closed. Call it with mu held.
func (fb *fbRecorder) userState() recState {
	if fb.endState != recRunning {
		return fb.endState
	}

	return fb.state
}

// countWriter counts the bytes that it writes to w.
type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

// read writes the updates of the server to the gzip file until the
// connection ends or the file reaches maxSize. It ends the file with a marker
// after a stop or a VM exit, and when a paused recording ends. The marker of a
// paused recording has the time of the pause. Then it closes the gzip writer,
// the file, and the connection.
func (fb *fbRecorder) read() {
	defer close(fb.readDone)

	out := &countWriter{w: fb.file}
	writer := gzip.NewWriter(out)
	sr := &serverReader{r: fb.Conn}

	state := recConnEnded
	var rest time.Duration // time since the last update in the file
	var werr, end error
	for end == nil {
		offset, msg, err := fb.next(sr)
		if err != nil {
			rest, end = offset, err
		} else if msg != nil {
			werr = fb.writeUpdate(writer, offset, msg)
			end = werr
			if werr == nil && fb.maxSize > 0 && out.n >= fb.maxSize {
				state = recFull
				end = fmt.Errorf("file reached maxsize %v", fb.maxSize)
			}
		}
	}

	fb.mu.Lock()
	paused, endTime := fb.state == recPaused, time.Now()
	if paused {
		endTime = fb.pausedAt
	}
	rest += fb.mark(endTime)
	fb.endState = state
	fb.mu.Unlock()

	marker := state != recFull && werr == nil && (paused || fb.waitStop())

	select {
	case <-fb.stopping:
		log.Debug("fb recording %v stopped: %v", fb.file.Name(), end)
	default:
		log.Info("fb recording %v ended: %v", fb.file.Name(), end)
	}

	if marker {
		// an update with no rectangles marks the end time
		werr = fb.writeUpdate(writer, rest, []byte{TypeFramebufferUpdate, 0, 0, 0})
	}

	// after a failed write, Close returns the same error
	if err := writer.Close(); werr == nil {
		werr = err
	}

	var errs []error
	if werr != nil {
		errs = append(errs, fmt.Errorf("write %v: %v", fb.file.Name(), werr))
	}
	if err := fb.file.Close(); err != nil {
		errs = append(errs, fmt.Errorf("close %v: %v", fb.file.Name(), err))
	}
	for _, err := range errs {
		log.Error("fb recording: %v", err)
	}

	fb.readErr = errors.Join(errs...)

	_ = fb.closeConn() // Stop returns the error

	fb.mu.Lock()
	fb.state = state
	fb.mu.Unlock()
}

// waitStop reports whether a stop ends the recording. It waits for expectStop
// for stopGrace, because the VM exit hook calls StopVM after the connection
// ends.
func (fb *fbRecorder) waitStop() bool {
	timer := time.NewTimer(fb.stopGrace)
	defer timer.Stop()

	select {
	case <-fb.stopping:
		return true
	case <-timer.C:
		return false
	}
}

// next reads the next server message. It returns the bytes of an update and
// the time from the previous update to its first byte. It returns nil for a
// message that does not go into the file, and for an update that starts while
// the recording is paused. With an error, the time is that of an update that
// the end of the connection cut.
func (fb *fbRecorder) next(sr *serverReader) (time.Duration, []byte, error) {
	msgType, err := sr.readType()
	if err != nil {
		return 0, nil, err
	}

	var offset time.Duration
	var keep bool
	if msgType == TypeFramebufferUpdate {
		fb.mu.Lock()
		if keep = fb.state == recRunning; keep {
			offset = fb.mark(time.Now())
		}
		fb.mu.Unlock()
	}

	msg, err := sr.readBody(msgType)
	if err != nil {
		return offset, nil, err
	}

	if sr.resized {
		// ask for the full screen at the new size
		fb.mu.Lock()
		fb.keyFrame = time.Time{}
		fb.mu.Unlock()
	}

	if !keep {
		if sr.resized {
			fb.resize = desktopSizeRect(sr.width, sr.height)
		}
		return 0, nil, nil
	}

	if fb.resize != nil {
		// the file needs the size change that the pause dropped, in the same
		// update, so that a player does not show the old screen at the new size
		msg, fb.resize = prependRect(msg, fb.resize), nil
	}

	return offset, msg, nil
}

// writeUpdate writes one update as chunks. The first chunk has the offset,
// and the others have offset 0. It flushes w, so that the file on disk holds
// each update.
func (fb *fbRecorder) writeUpdate(w *gzip.Writer, offset time.Duration, msg []byte) error {
	for len(msg) > 0 {
		n := min(len(msg), fbChunkSize)
		if err := fb.writeChunk(w, offset.Nanoseconds(), msg[:n]); err != nil {
			return err
		}
		offset, msg = 0, msg[n:]
	}

	return w.Flush()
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

// request asks for the changes of the screen every fbRequestInterval, and for
// the full screen as nextRequest says, until Stop or the end of the reader. A
// paused recording asks for nothing. QEMU clamps the rectangle to the current
// screen size, so the frames follow a guest resize.
func (fb *fbRecorder) request() {
	ticker := time.NewTicker(fbRequestInterval)
	defer ticker.Stop()

	for {
		if req := fb.nextRequest(time.Now()); req != nil {
			if err := req.Write(fb.Conn); err != nil {
				log.Debug("fb update request failed: %v", err)
				return
			}
		}

		select {
		case <-fb.done:
			return
		case <-fb.readDone:
			return
		case <-ticker.C:
		}
	}
}

// nextRequest returns the request to send now, or nil when the recording does
// not run. It asks for the full screen at the start, every fbKeyFrameInterval,
// after a change of the screen size, and after a pause.
func (fb *fbRecorder) nextRequest(now time.Time) *FramebufferUpdateRequest {
	fb.mu.Lock()
	defer fb.mu.Unlock()

	if fb.state != recRunning {
		return nil
	}

	req := &FramebufferUpdateRequest{Incremental: 1, Width: 0xffff, Height: 0xffff}
	if fb.keyFrame.IsZero() || now.Sub(fb.keyFrame) >= fbKeyFrameInterval {
		req.Incremental = 0
		fb.keyFrame = now
	}

	return req
}
