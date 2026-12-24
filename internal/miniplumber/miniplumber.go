// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

// miniplumber is a package to facilitate communication pipelines between
// registered readers and writers across a distributed meshage environment.
// miniplumber supports plumbing to external programs over stdio, similar to
// unix pipelines, supports trees of communication pipelines, and configurable
// delivery options.
package miniplumber

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	TIMEOUT   = time.Duration(10 * time.Second)
	TOKEN_MAX = 1024 * 1024
)

const (
	SCHEDULE_ALL = -1
)

const (
	MODE_ALL = iota
	MODE_RR
	MODE_RND
)

// queryTimeout is how long a query for the readers of a pipe waits for each
// host. It is a variable only so that tests can shorten it.
var queryTimeout = TIMEOUT

// errPipeReplaced reports that a value was sent with a pipe that has since
// been deleted, and possibly made again under the same name.
var errPipeReplaced = errors.New("pipe was deleted or replaced")

// errStageStopped reports that a stage was stopped before its FIFO had a reader.
var errStageStopped = errors.New("pipeline stage was stopped")

// errOpenField reports a quoted field that has no end, or that ends inside its
// first word.
var errOpenField = errors.New("a quoted field does not end at the end of a word")

const (
	MESSAGE_FORWARD = iota
	MESSAGE_QUERY
	MESSAGE_QUERY_RESPONSE
	MESSAGE_VIA_WRITE
	MESSAGE_VIA_HOST
)

// mesh is what the plumber needs from a meshage node to talk to the plumbers
// on the other hosts of a distributed environment.
type mesh interface {
	Name() string
	Set(recipients []string, body interface{}) ([]string, error)
	Broadcast(body interface{}) ([]string, error)
}

type Plumber struct {
	node      mesh                  // meshage node to use for distributed environments
	Messages  chan *meshage.Message // incoming messages from meshage
	pipes     map[string]*Pipe
	pipelines map[string]*pipeline
	lock      sync.Mutex
	tidLock   sync.Mutex
	tids      map[int64]*tid
}

type tid struct {
	TID  int64
	C    chan *Message
	Done chan struct{}
	once sync.Once
}

type Pipe struct {
	name          string
	mode          int
	readers       map[int64]*Reader
	numWriters    int
	lock          sync.Mutex
	lastRecipient int64
	last          string
	log           bool
	viaCommand    []string
	viaHost       string
	readerCache   []int64
	numMessages   int64
	writes        []string // values queued by Write, sent in order by drainWrites
	writing       bool
	deleteQueued  bool // PipeDeleteAfterWrites deletes the pipe when writes is empty
}

type Reader struct {
	C    chan string
	Done chan struct{}
	once sync.Once
	ID   int64

	lock   sync.Mutex // held while sending on C so C is not closed mid-send
	closed bool
}

type pipeline struct {
	name       string
	production []string
	stages     []*stage // one for each element of production
}

// stage is a running element of a pipeline. The stages before it stop when it
// ends, because nothing reads their output any more. The stages after it get the
// end of their input and finish their work.
type stage struct {
	prev *stage // nil for the first stage

	// stop closes when the stage must end at once: at the delete of the pipeline,
	// or when nothing reads its output any more
	stop    chan struct{}
	stopper sync.Once

	ended chan struct{}
	ender sync.Once
}

type Message struct {
	TID     int64
	From    string
	Type    int
	Pipe    string
	Data    map[int64]string
	Readers []int64
	Value   string
}

type int64Sorter []int64

func (a int64Sorter) Len() int           { return len(a) }
func (a int64Sorter) Swap(i, j int)      { a[i], a[j] = a[j], a[i] }
func (a int64Sorter) Less(i, j int) bool { return a[i] < a[j] }

func (t *tid) Close() {
	t.once.Do(func() {
		close(t.Done)
	})
}

func (r *Reader) Close() {
	r.once.Do(func() {
		close(r.Done)
	})
}

// send delivers v unless the reader is closed first
func (r *Reader) send(v string) {
	r.lock.Lock()
	defer r.lock.Unlock()

	if r.closed {
		return
	}

	select {
	case <-r.Done:
	case r.C <- v:
	}
}

// New returns a new Plumber object over meshage node n
func New(n mesh) *Plumber {
	// a nil node must not become a mesh that is not nil
	if node, ok := n.(*meshage.Node); ok && node == nil {
		return newPlumber(nil)
	}

	return newPlumber(n)
}

func newPlumber(n mesh) *Plumber {
	p := &Plumber{
		node:      n,
		Messages:  make(chan *meshage.Message, 1024),
		pipes:     make(map[string]*Pipe),
		pipelines: make(map[string]*pipeline),
		tids:      make(map[int64]*tid),
	}

	if p.node != nil {
		go p.handleMessages()
	}

	return p
}

func (p *Plumber) forward(pipe string, pp *Pipe, data string, r int64) error {
	if p.node == nil {
		return nil
	}

	refreshed := false
	for {
		// refresh the reader cache before taking locks (see updateReaderCache)
		if r == SCHEDULE_ALL && !refreshed && p.hasVia(pipe) {
			if err := p.updateReaderCache(pipe); err != nil {
				return err
			}
			refreshed = true
		}

		m, ok, err := p.forwardMessage(pipe, pp, data, r, r != SCHEDULE_ALL || refreshed)
		if err != nil {
			return err
		}
		if !ok {
			// a via was set after the check above
			continue
		}

		_, err = p.node.Broadcast(m)
		return err
	}
}

// forwardMessage builds the message that forward broadcasts. ok is false if
// the pipe has a via and the reader cache was not refreshed for this value.
// It returns errPipeReplaced if pp is no longer the pipe with that name.
func (p *Plumber) forwardMessage(pipe string, pp *Pipe, data string, r int64, cached bool) (*Message, bool, error) {
	p.lock.Lock()
	defer p.lock.Unlock()

	m := &Message{
		From: p.node.Name(),
		Type: MESSAGE_FORWARD,
		Pipe: pipe,
		Data: make(map[int64]string),
	}

	if cur, ok := p.pipes[pipe]; !ok || cur != pp {
		return nil, false, errPipeReplaced
	}

	// forwarding with an enabled via is much more involved than just
	// forwarding the value unmodified. We instead create values for
	// /every/ recipient, possibly cached by the previous call to schedule,
	// and ship the list of recipient values up.
	pp.lock.Lock()
	defer pp.lock.Unlock()

	// no vias!
	if len(pp.viaCommand) == 0 {
		m.Data[r] = data
	} else {
		if !cached {
			return nil, false, nil
		}

		for _, k := range pp.readerCache {
			d, err := pp.via(withNewline(data))
			if err != nil {
				return nil, false, err
			}
			m.Data[k] = d
		}
	}

	return m, true, nil
}

func (p *Plumber) handleMessages() {
	for got := range p.Messages {
		m := got.Body.(Message)

		log.Debug("got message type %v from %v", m.Type, m.From)

		switch m.Type {
		case MESSAGE_FORWARD:
			p.writeNoForward(m.Pipe, m.Data)
		case MESSAGE_QUERY:
			p.sendReaders(&m)
		case MESSAGE_QUERY_RESPONSE:
			p.tidLock.Lock()
			t, ok := p.tids[m.TID]
			p.tidLock.Unlock()

			if !ok {
				log.Errorln("dropping message for invalid TID: ", m.TID)
				continue
			}

			select {
			case t.C <- &m:
			case <-t.Done:
			}
		case MESSAGE_VIA_WRITE:
			p.Write(m.Pipe, m.Value)
		case MESSAGE_VIA_HOST:
			p.lock.Lock()

			if _, ok := p.pipes[m.Pipe]; !ok {
				p.pipes[m.Pipe] = &Pipe{
					name:    m.Pipe,
					readers: make(map[int64]*Reader),
				}
			}
			pp := p.pipes[m.Pipe]

			pp.lock.Lock()

			if m.Value != "" {
				pp.viaHost = m.Value
			} else {
				pp.viaHost = p.node.Name()
			}

			pp.lock.Unlock()
			p.lock.Unlock()
		default:
			log.Error("unknown plumber message type: %v", m.Type)
		}
	}
}

func (p *Plumber) newTID() *tid {
	p.tidLock.Lock()
	defer p.tidLock.Unlock()

	t := &tid{
		TID:  rand.Int63(),
		C:    make(chan *Message),
		Done: make(chan struct{}),
	}

	p.tids[t.TID] = t

	return t
}

func (p *Plumber) unregisterTID(t *tid) {
	t.Close()

	p.tidLock.Lock()
	defer p.tidLock.Unlock()

	delete(p.tids, t.TID)
}

func (p *Plumber) sendReaders(m *Message) {
	resp := &Message{
		TID:  m.TID,
		From: p.node.Name(),
		Type: MESSAGE_QUERY_RESPONSE,
		Pipe: m.Pipe,
	}

	p.lock.Lock()
	if pp, ok := p.pipes[m.Pipe]; ok {
		pp.lock.Lock()
		for k, _ := range pp.readers {
			resp.Readers = append(resp.Readers, k)
		}
		pp.lock.Unlock()
	}
	p.lock.Unlock()

	_, err := p.node.Set([]string{m.From}, resp)
	if err != nil {
		log.Errorln(err)
	}
}

// Plumb starts a pipeline of the elements in production. It returns an error if
// a process does not start or a file does not open. The open of a FIFO waits for
// a reader of the FIFO, so Plumb does not wait for it and only logs its error.
func (p *Plumber) Plumb(production ...string) error {
	if len(production) == 0 {
		return errors.New("a pipeline needs an element")
	}

	for i, element := range production {
		if strings.HasPrefix(element, "file://") {
			if i == 0 {
				return fmt.Errorf("file terminal cannot be the first pipeline element: %v", element)
			}
			if i != len(production)-1 {
				return fmt.Errorf("file terminal must be the final pipeline element: %v", element)
			}
		} else if f, err := fieldsQuoteEscape("\"", element); err != nil {
			return fmt.Errorf("invalid pipeline element: %q: %w", element, err)
		} else if len(f) == 0 {
			return fmt.Errorf("invalid pipeline element: %q", element)
		}
	}

	// pipelines are unique by their string name, which may be an issue
	// down the road
	name := strings.Join(production, " ")

	log.Debug("got production: %v", name)

	// the stages must exist before the pipeline can be found and deleted
	pl := newPipeline(name, production)

	p.lock.Lock()
	if _, ok := p.pipelines[name]; ok {
		p.lock.Unlock()
		return fmt.Errorf("pipeline already exists: %v", production)
	}
	p.pipelines[name] = pl
	p.lock.Unlock()

	if err := p.startPipeline(pl); err != nil {
		pl.delete()
		p.removePipeline(pl)
		return err
	}

	return nil
}

func (p *Plumber) removePipeline(pl *pipeline) {
	p.lock.Lock()
	defer p.lock.Unlock()

	delete(p.pipelines, pl.name)
}

func (p *Plumber) Via(pipe string, command []string) {
	p.lock.Lock()
	defer p.lock.Unlock()

	if _, ok := p.pipes[pipe]; !ok {
		p.pipes[pipe] = &Pipe{
			name:    pipe,
			readers: make(map[int64]*Reader),
		}
	}
	pp := p.pipes[pipe]

	pp.lock.Lock()
	defer pp.lock.Unlock()

	pp.viaCommand = command

	// a plumber without a mesh has no other hosts to tell
	if p.node == nil {
		return
	}

	m := &Message{
		From:  p.node.Name(),
		Type:  MESSAGE_VIA_HOST,
		Pipe:  pipe,
		Value: p.node.Name(),
	}

	pp.viaHost = p.node.Name()

	if len(command) == 0 {
		m.Value = ""
	}

	_, err := p.node.Broadcast(m)
	if err != nil {
		log.Errorln(err)
	}
}

func (p *Plumber) Mode(pipe string, mode int) {
	p.lock.Lock()
	defer p.lock.Unlock()

	if _, ok := p.pipes[pipe]; !ok {
		p.pipes[pipe] = &Pipe{
			name:    pipe,
			readers: make(map[int64]*Reader),
		}
	}
	pp := p.pipes[pipe]

	pp.lock.Lock()
	defer pp.lock.Unlock()

	pp.mode = mode
}

func (p *Plumber) Log(pipe string, mode bool) {
	p.lock.Lock()
	defer p.lock.Unlock()

	if _, ok := p.pipes[pipe]; !ok {
		p.pipes[pipe] = &Pipe{
			name:    pipe,
			readers: make(map[int64]*Reader),
		}
	}
	pp := p.pipes[pipe]

	pp.lock.Lock()
	defer pp.lock.Unlock()

	pp.Log(mode)
}

func (p *Plumber) PipelineDelete(production ...string) error {
	p.lock.Lock()
	defer p.lock.Unlock()

	name := strings.Join(production, " ")
	if pp, ok := p.pipelines[name]; !ok {
		return fmt.Errorf("no such pipeline: %v", production)
	} else {
		pp.delete()
		return nil
	}
}

func (p *Plumber) PipelineDeleteAll() error {
	p.lock.Lock()
	defer p.lock.Unlock()

	for _, pl := range p.pipelines {
		pl.delete()
	}
	return nil
}

func (p *Plumber) PipeDelete(pipe string) error {
	p.lock.Lock()
	defer p.lock.Unlock()

	if pp, ok := p.pipes[pipe]; ok {
		pp.lock.Lock()
		defer pp.lock.Unlock()

		return p.deletePipe(pipe, pp)
	} else {
		return fmt.Errorf("no such pipe: %v", pipe)
	}
}

// PipeDeleteAfterWrites deletes pipe as PipeDelete does, but only after the
// values that Write queued for it reach its readers. If values are queued, it
// returns at once and drainWrites deletes the pipe.
func (p *Plumber) PipeDeleteAfterWrites(pipe string) error {
	p.lock.Lock()
	defer p.lock.Unlock()

	pp, ok := p.pipes[pipe]
	if !ok {
		return fmt.Errorf("no such pipe: %v", pipe)
	}

	pp.lock.Lock()
	defer pp.lock.Unlock()

	if pp.numWriters != 0 {
		return fmt.Errorf("cannot delete named pipe with open writers")
	}

	if pp.writing {
		pp.deleteQueued = true
		return nil
	}

	return p.deletePipe(pipe, pp)
}

// deletePipe drops the values queued for pp, closes its readers, and removes
// it. The plumber and pipe locks must be held.
func (p *Plumber) deletePipe(pipe string, pp *Pipe) error {
	if pp.numWriters != 0 {
		return fmt.Errorf("cannot delete named pipe with open writers")
	}

	// values still queued by Write have nowhere to go
	pp.writes = nil

	// kill all of the readers
	for _, c := range pp.readers {
		c.Close()
	}
	delete(p.pipes, pipe)

	return nil
}

// deleteAfterWrites deletes pp for PipeDeleteAfterWrites once its queue is
// empty. It returns false if Write queued more values first.
func (p *Plumber) deleteAfterWrites(pipe string, pp *Pipe) bool {
	p.lock.Lock()
	defer p.lock.Unlock()

	pp.lock.Lock()
	defer pp.lock.Unlock()

	if len(pp.writes) != 0 {
		return false
	}

	pp.writes = nil
	pp.writing = false
	pp.deleteQueued = false

	// PipeDelete can have deleted or replaced the pipe already
	if cur, ok := p.pipes[pipe]; ok && cur == pp {
		if err := p.deletePipe(pipe, pp); err != nil {
			log.Error("delete pipe %v: %v", pipe, err)
		}
	}

	return true
}

// PipeDeleteAll deletes each pipe that it can. It returns the error of the
// first pipe, in name order, that it cannot delete.
func (p *Plumber) PipeDeleteAll() error {
	p.lock.Lock()
	defer p.lock.Unlock()

	var pipes []string
	for pipe := range p.pipes {
		pipes = append(pipes, pipe)
	}
	sort.Strings(pipes)

	var first error
	for _, pipe := range pipes {
		pp := p.pipes[pipe]

		pp.lock.Lock()
		err := p.deletePipe(pipe, pp)
		pp.lock.Unlock()

		if first == nil {
			first = err
		}
	}
	return first
}

func (p *Plumber) Pipes() []*Pipe {
	p.lock.Lock()
	defer p.lock.Unlock()

	var keys []string
	var ret []*Pipe

	for k, _ := range p.pipes {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, v := range keys {
		ret = append(ret, p.pipes[v])
	}

	return ret
}

// Pipelines returns a sorted list of pipeline production strings
func (p *Plumber) Pipelines() []string {
	p.lock.Lock()
	defer p.lock.Unlock()

	var ret []string

	for k, _ := range p.pipelines {
		ret = append(ret, k)
	}

	sort.Strings(ret)

	return ret
}

func (p *Plumber) NewReader(pipe string) *Reader {
	p.lock.Lock()
	defer p.lock.Unlock()

	return p.newReader(pipe)
}

func (p *Plumber) id() int64 {
	return rand.Int63()
}

// assume the lock is held
func (p *Plumber) newReader(pipe string) *Reader {
	log.Debug("newReader: %v", pipe)

	r := &Reader{
		C:    make(chan string),
		Done: make(chan struct{}),
		ID:   p.id(),
	}

	if _, ok := p.pipes[pipe]; !ok {
		p.pipes[pipe] = &Pipe{
			name:    pipe,
			readers: make(map[int64]*Reader),
		}
	}
	pp := p.pipes[pipe]
	// pp.lock, not p.lock, guards readers: a closing reader deletes itself
	// under pp.lock only
	pp.lock.Lock()
	pp.readers[r.ID] = r
	pp.lock.Unlock()

	go func() {
		<-r.Done

		r.lock.Lock()
		r.closed = true
		close(r.C)
		r.lock.Unlock()

		pp.lock.Lock()
		defer pp.lock.Unlock()
		delete(pp.readers, r.ID)
	}()

	return r
}

func (p *Plumber) NewWriter(pipe string) chan<- string {
	w, _ := p.NewWriterDone(pipe)
	return w
}

// NewWriterDone is like NewWriter, and also returns a channel that is closed
// once the writer has been closed and every message sent on it has been given
// to the plumber. The plumber logs a message that it cannot deliver.
func (p *Plumber) NewWriterDone(pipe string) (chan<- string, <-chan struct{}) {
	p.lock.Lock()
	defer p.lock.Unlock()

	return p.newWriter(pipe)
}

// assume the lock is held
func (p *Plumber) newWriter(pipe string) (chan<- string, <-chan struct{}) {
	log.Debug("newWriter: %v", pipe)

	c := make(chan string)
	done := make(chan struct{})

	if _, ok := p.pipes[pipe]; !ok {
		p.pipes[pipe] = &Pipe{
			name:    pipe,
			readers: make(map[int64]*Reader),
		}
	}
	pp := p.pipes[pipe]
	pp.lock.Lock()
	pp.numWriters++
	pp.lock.Unlock()

	go func() {
		defer close(done)

		for v := range c {
			p.send(pipe, pp, v)
		}
		pp.lock.Lock()
		pp.numWriters--
		pp.lock.Unlock()
	}()

	return c, done
}

// send delivers v to the readers of pipe, both local and across meshage
func (p *Plumber) send(pipe string, pp *Pipe, v string) {
	// don't do local writes if the via doesn't belong to
	// us - post it to the owner instead.
	if p.node != nil {
		pp.lock.Lock()
		viaHost := pp.viaHost
		pp.lock.Unlock()

		if viaHost != p.node.Name() && viaHost != "" {
			p.lock.Lock()

			if cur, ok := p.pipes[pipe]; !ok || cur != pp {
				p.lock.Unlock()
				log.Debug("dropping value for pipe %v: %v", pipe, errPipeReplaced)
				return
			}

			m := &Message{
				From: p.node.Name(),
				Type: MESSAGE_VIA_WRITE,
				Pipe: pipe,
			}

			m.Value = v

			_, err := p.node.Set([]string{viaHost}, m)
			if err != nil {
				log.Errorln(err)
			}
			p.lock.Unlock()

			return
		}
	}

	r, err := p.schedule(pipe, pp)
	if err == nil {
		err = p.forward(pipe, pp, v, r)
	}
	if errors.Is(err, errPipeReplaced) {
		log.Debug("dropping value for pipe %v: %v", pipe, err)
		return
	} else if err != nil {
		log.Errorln(err)
		return
	}

	pp.write(v, r)
}

// Write sends value to pipe without waiting for it to be delivered. Values
// written to the same pipe are delivered in the order they were written.
func (p *Plumber) Write(pipe string, value string) {
	p.lock.Lock()
	defer p.lock.Unlock()

	if _, ok := p.pipes[pipe]; !ok {
		p.pipes[pipe] = &Pipe{
			name:    pipe,
			readers: make(map[int64]*Reader),
		}
	}
	pp := p.pipes[pipe]

	pp.lock.Lock()
	defer pp.lock.Unlock()

	pp.writes = append(pp.writes, value)

	// a single goroutine per pipe sends queued values so they stay in order
	if !pp.writing {
		pp.writing = true
		go p.drainWrites(pipe, pp)
	}
}

// drainWrites sends the values queued by Write until none remain
func (p *Plumber) drainWrites(pipe string, pp *Pipe) {
	for {
		pp.lock.Lock()
		if len(pp.writes) == 0 && pp.deleteQueued {
			pp.lock.Unlock()
			if p.deleteAfterWrites(pipe, pp) {
				return
			}
			continue
		}
		if len(pp.writes) == 0 {
			// drop the array that a large backlog left behind
			pp.writes = nil
			pp.writing = false
			pp.lock.Unlock()
			return
		}

		v := pp.writes[0]
		pp.writes[0] = ""
		pp.writes = pp.writes[1:]
		pp.lock.Unlock()

		p.send(pipe, pp, v)
	}
}

// Based on the pipe mode, choose a recipient - system wide. This means
// querying other plumber's state over meshage. It returns errPipeReplaced if
// pp is no longer the pipe with that name.
func (p *Plumber) schedule(pipe string, pp *Pipe) (int64, error) {
	var readers []int64

	p.lock.Lock()
	cur, ok := p.pipes[pipe]
	p.lock.Unlock()

	if !ok || cur != pp {
		return 0, errPipeReplaced
	}

	pp.lock.Lock()
	mode := pp.mode
	pp.lock.Unlock()

	if mode == MODE_ALL {
		return SCHEDULE_ALL, nil
	}

	// refresh the reader cache before taking locks (see updateReaderCache)
	err := p.updateReaderCache(pipe)
	if err != nil {
		return 0, err
	}

	pp.lock.Lock()
	defer pp.lock.Unlock()

	// the mode may have changed while unlocked
	if pp.mode == MODE_ALL {
		return SCHEDULE_ALL, nil
	}

	for k, _ := range pp.readers {
		readers = append(readers, k)
	}

	readers = append(readers, pp.readerCache...)

	sort.Sort(int64Sorter(readers))

	if len(readers) == 0 {
		return SCHEDULE_ALL, nil
	}

	// pick a winner!
	switch pp.mode {
	case MODE_RR:
		i := sort.Search(len(readers), func(i int) bool { return readers[i] > pp.lastRecipient })
		if i == len(readers) {
			i = 0
		}
		pp.lastRecipient = readers[i]
		return readers[i], nil
	case MODE_RND:
		return readers[rand.Intn(len(readers))], nil
	}

	// we should never get here
	return 0, nil
}

// TODO: maybe don't update on /every/ call, but instead set some kind of max
// rate
// The caller must not hold the plumber or pipe locks: responses arrive through
// handleMessages, which may be waiting on them.
func (p *Plumber) updateReaderCache(pipe string) error {
	if p.node == nil {
		return nil
	}

	t := p.newTID()
	defer p.unregisterTID(t)

	readers := []int64{}

	// get readers from other plumbers
	m := &Message{
		TID:  t.TID,
		From: p.node.Name(),
		Type: MESSAGE_QUERY,
		Pipe: pipe,
	}

	nodes, err := p.node.Broadcast(m)
	if err != nil {
		return err
	}

	// wait for n responses, or a timeout
	for i := 0; i < len(nodes); i++ {
		select {
		case resp := <-t.C:
			if log.WillLog(log.DEBUG) {
				log.Debugln("got response: ", resp)
			}
			readers = append(readers, resp.Readers...)
		case <-time.After(queryTimeout):
			return fmt.Errorf("timeout")
		}
	}

	p.lock.Lock()
	defer p.lock.Unlock()

	if pp, ok := p.pipes[pipe]; ok {
		pp.lock.Lock()
		pp.readerCache = readers
		pp.lock.Unlock()
	}

	return nil
}

// hasVia reports whether pipe has a via command
func (p *Plumber) hasVia(pipe string) bool {
	p.lock.Lock()
	defer p.lock.Unlock()

	pp, ok := p.pipes[pipe]
	if !ok {
		return false
	}

	pp.lock.Lock()
	defer pp.lock.Unlock()

	return len(pp.viaCommand) != 0
}

// write to a named pipe without forwarding the message over meshage or
// scheduling its delivery
func (p *Plumber) writeNoForward(pipe string, data map[int64]string) {
	p.lock.Lock()
	pp, ok := p.pipes[pipe]
	p.lock.Unlock()

	// pp.write can wait on readers, which may need the plumber lock
	if ok {
		for r, v := range data {
			pp.write(v, r)
		}
	}
}

// startPipeline starts the elements of pl. The plumber lock must not be held.
func (p *Plumber) startPipeline(pl *pipeline) error {
	// Each link connects an element to the output of the element before it. The
	// links run after the starts, so a start error leaves no new pipe behind.
	var links []func(in <-chan string) <-chan string

	for i, e := range pl.production {
		log.Debug("starting pipeline production element: %v", e)

		s, first, last := pl.stages[i], i == 0, i == len(pl.production)-1

		// looks like a file terminal
		if strings.HasPrefix(e, "file://") {
			path := strings.TrimPrefix(e, "file://")
			f, err := openTerminal(path)
			if err != nil {
				return err
			}
			links = append(links, func(in <-chan string) <-chan string {
				go s.fileTerminal(path, f, in)
				return nil
			})
			continue
		}

		// start a process if it looks like a process, otherwise create
		// a pipe
		f, _ := fieldsQuoteEscape("\"", e) // Plumb rejected an error
		process, err := exec.LookPath(f[0])
		if err == nil {
			f[0] = process

			// don't write data on stdout/err if this is the last stage
			stdin, out, err := s.exec(f, !first, !last)
			if err != nil {
				return err
			}
			links = append(links, func(in <-chan string) <-chan string {
				if in != nil {
					go s.feed(stdin, in)
				}
				return out
			})
			continue
		}

		// looks like a named pipe
		links = append(links, func(in <-chan string) <-chan string {
			var r *Reader
			var out <-chan string

			// don't produce output if this is the final stage
			if !last {
				r = p.NewReader(e)
				out = r.C
			}

			var w chan<- string
			var delivered <-chan struct{}

			// don't produce input if this is the first stage
			if !first {
				w, delivered = p.NewWriterDone(e)
			}
			go s.pipe(r, w, delivered, in)
			return out
		})
	}

	var b <-chan string
	for _, link := range links {
		b = link(b)
	}

	go func() {
		<-pl.stages[len(pl.stages)-1].ended

		p.removePipeline(pl)
	}()

	return nil
}

func newPipeline(name string, production []string) *pipeline {
	pl := &pipeline{name: name, production: production}

	var prev *stage
	for range production {
		prev = &stage{prev: prev, stop: make(chan struct{}), ended: make(chan struct{})}
		pl.stages = append(pl.stages, prev)
	}

	return pl
}

// delete ends each stage at once
func (pl *pipeline) delete() {
	log.Debug("closing pipeline: %v", pl.name)

	for _, s := range pl.stages {
		s.cancel()
	}
}

// cancel tells the stage, if there is one, to end at once
func (s *stage) cancel() {
	if s != nil {
		s.stopper.Do(func() { close(s.stop) })
	}
}

// end reports that the stage ended
func (s *stage) end() {
	s.ender.Do(func() { close(s.ended) })
	s.prev.cancel()
}

// logError logs an I/O error that the end of the stage did not cause
func (s *stage) logError(err error) {
	select {
	case <-s.stop:
		return
	default:
	}

	if !errors.Is(err, os.ErrClosed) {
		log.Errorln(err)
	}
}

// exec starts a process. It returns the stdin of the process if read is set,
// and the lines of its stdout if write is set.
func (s *stage) exec(production []string, read, write bool) (io.WriteCloser, <-chan string, error) {
	log.Debug("exec: %v, %v", production, write)

	cmd := &exec.Cmd{
		Path: production[0],
		Args: production,
	}

	var stdin io.WriteCloser
	var stdout io.ReadCloser
	var err error

	if read {
		if stdin, err = cmd.StdinPipe(); err != nil {
			return nil, nil, err
		}
	}
	if write {
		if stdout, err = cmd.StdoutPipe(); err != nil {
			return nil, nil, err
		}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, err
	}

	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}

	// command is running

	go func() {
		r := bufio.NewReader(stderr)
		for {
			d, err := r.ReadString('\n')
			if d := strings.TrimSpace(d); d != "" {
				log.Debug("plumber: %v: %v", cmd.Path, d)
			}
			if err != nil {
				break
			}
		}
	}()

	var out chan string
	scanned := make(chan struct{})
	if write {
		out = make(chan string)
		go func() {
			defer close(scanned)
			s.scan(stdout, out)
		}()
	} else {
		close(scanned)
	}

	go func() {
		// reap the process when it exits. cmd.Wait would also close stdout,
		// which can still have output.
		cmd.Process.Wait()

		// a child of the process can still have its stdin or stdout open
		if read {
			stdin.Close()
		}
		s.prev.cancel()
		<-scanned
		s.end()
	}()

	go func() {
		select {
		case <-s.ended:
		case <-s.stop:
			cmd.Process.Kill()
			s.end()

			// end a read or a write that a child of the process blocks
			if read {
				stdin.Close()
			}
			if write {
				stdout.Close()
			}
		}
	}()

	return stdin, out, nil
}

// feed writes in to the stdin of the process
func (s *stage) feed(stdin io.WriteCloser, in <-chan string) {
	defer stdin.Close()

	for v := range in {
		if _, err := io.WriteString(stdin, v); err != nil {
			s.logError(err)
			// the process can go on without more input
			s.prev.cancel()
			return
		}
	}
}

// scan sends each line of the stdout of the process to out
func (s *stage) scan(stdout io.ReadCloser, out chan<- string) {
	defer close(out)
	defer stdout.Close()

	scanner := bufio.NewScanner(stdout)
	buf := make([]byte, 0, TOKEN_MAX)
	scanner.Buffer(buf, TOKEN_MAX)
	for scanner.Scan() {
		select {
		case out <- scanner.Text() + "\n":
		case <-s.stop:
			return
		}
		log.Debug("exec got: %v", scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		s.logError(err)
		s.cancel()
	}
}

// pipe writes in to a named pipe with w, until in ends, and closes r, the reader
// of the pipe for the next stage. The first stage has no w, and the last has no r.
func (s *stage) pipe(r *Reader, w chan<- string, delivered <-chan struct{}, in <-chan string) {
	log.Debug("pipe")

	defer s.end()

	var closed <-chan struct{}
	if r != nil {
		defer r.Close()
		closed = r.Done
	}

	if w == nil {
		select {
		case <-closed:
		case <-s.stop:
		}
		return
	}

	s.copy(w, in)
	close(w)

	// r must get the last value before it closes. This does not wait for a via
	// on another node, so r can lose the values that such a via returns.
	select {
	case <-delivered:
	case <-s.stop:
	}
}

// copy sends the values of in to out, until in ends
func (s *stage) copy(out chan<- string, in <-chan string) {
	for {
		select {
		case v, ok := <-in:
			if !ok {
				return
			}
			select {
			case out <- v:
			case <-s.stop:
				return
			}
			log.Debug("pipe got: %v", v)
		case <-s.stop:
			return
		}
	}
}

// fileTerminal writes all incoming data to f. If f is nil, path is a FIFO and
// fileTerminal opens it in the background.
func (s *stage) fileTerminal(path string, f *os.File, in <-chan string) {
	log.Debug("fileTerminal: %v", path)

	defer s.end()

	if f == nil {
		var err error
		f, err = openFIFO(path, s.stop)
		if errors.Is(err, errStageStopped) {
			return
		} else if err != nil {
			log.Errorln(err)
			return
		}
	}
	defer f.Close()

	returned := make(chan struct{})
	defer close(returned)
	go func() {
		select {
		case <-s.stop:
			// ends a write to a FIFO whose reader does not read. A
			// regular file has no deadline and needs none.
			f.SetWriteDeadline(time.Now())
		case <-returned:
		}
	}()

	for {
		select {
		case v, ok := <-in:
			if !ok {
				return
			}
			if _, err := f.WriteString(v); errors.Is(err, os.ErrDeadlineExceeded) {
				log.Debug("dropping value for deleted file terminal %v", path)
				return
			} else if err != nil {
				log.Errorln(err)
				return
			}
		case <-s.stop:
			return
		}
	}
}

// openTerminal opens the file of a file terminal. If the file exists it is
// appended to; otherwise it is created. It returns nil for a FIFO, because the
// open of a FIFO waits for a reader.
func openTerminal(path string) (*os.File, error) {
	if fi, err := os.Stat(path); err == nil && fi.Mode()&os.ModeNamedPipe != 0 {
		return nil, nil
	}

	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
}

// openFIFO opens a FIFO for writing. The open of a FIFO blocks until the FIFO
// has a reader, so openFIFO polls it, to return errStageStopped when stop
// closes.
func openFIFO(path string, stop <-chan struct{}) (*os.File, error) {
	for {
		// no O_CREATE: a FIFO that goes away must not become a regular file
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|syscall.O_NONBLOCK, 0)
		if err == nil {
			if err := checkFIFO(f, path); err != nil {
				f.Close()
				return nil, err
			}
			return f, nil
		}
		if !errors.Is(err, syscall.ENXIO) {
			return nil, err
		}

		select {
		case <-stop:
			return nil, errStageStopped
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// checkFIFO returns an error if f, which was opened at path, is not a FIFO, or
// is a FIFO that the host protects from this process.
func checkFIFO(f *os.File, path string) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeNamedPipe == 0 {
		return &os.PathError{Op: "open", Path: path, Err: syscall.EACCES}
	}

	return checkProtectedFIFO(fi, path)
}

func (p *Pipe) Name() string {
	p.lock.Lock()
	defer p.lock.Unlock()

	return p.name
}

func (p *Pipe) Mode() string {
	p.lock.Lock()
	defer p.lock.Unlock()

	switch p.mode {
	case MODE_ALL:
		return "all"
	case MODE_RR:
		return "round-robin"
	case MODE_RND:
		return "random"
	default:
		log.Fatal("unknown mode: %v", p.mode)
	}
	return ""
}

func (p *Pipe) NumReaders() int {
	p.lock.Lock()
	defer p.lock.Unlock()

	return len(p.readers)
}

func (p *Pipe) NumWriters() int {
	p.lock.Lock()
	defer p.lock.Unlock()

	return p.numWriters
}

func (p *Pipe) Last() string {
	p.lock.Lock()
	defer p.lock.Unlock()

	return p.last
}

func (p *Pipe) Log(mode bool) {
	p.log = mode
}

func (p *Pipe) GetVia() string {
	p.lock.Lock()
	defer p.lock.Unlock()

	return strings.Join(p.viaCommand, " ")
}

func (p *Pipe) NumMessages() int64 {
	p.lock.Lock()
	defer p.lock.Unlock()

	return p.numMessages
}

// pipe lock is already held
func (p *Pipe) via(value string) (string, error) {
	if len(p.viaCommand) == 0 {
		return value, nil
	}

	process, err := exec.LookPath(p.viaCommand[0])
	if err != nil {
		return "", err
	}

	stdin := bytes.NewBufferString(value)
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	cmd := &exec.Cmd{
		Path:   process,
		Args:   p.viaCommand,
		Stdin:  stdin,
		Stdout: &stdout,
		Stderr: &stderr,
	}

	err = cmd.Run()
	if err != nil {
		return "", fmt.Errorf("%v: %v", err, stderr.String())
	}

	return stdout.String(), nil
}

// messages must end in a newline, because things like scanners depend
// on them. Add a newline if it doesn't already exist.
func withNewline(value string) string {
	if !strings.HasSuffix(value, "\n") {
		value += "\n"
	}
	return value
}

// don't assume the plumber lock is held
func (p *Pipe) write(value string, r int64) {
	// values are sent after the pipe lock is released, so a reader that is
	// slow or waiting on the plumber cannot block other users of the pipe
	type delivery struct {
		reader *Reader
		value  string
	}
	var out []delivery
	defer func() {
		for _, d := range out {
			d.reader.send(d.value)
		}
	}()

	p.lock.Lock()
	defer p.lock.Unlock()

	value = withNewline(value)

	if r == SCHEDULE_ALL {
		p.last = value
		if p.log {
			log.Debug("%s", fmt.Sprintf("pipe %v: %v", p.name, strings.TrimSpace(value)))
		}
		for _, c := range p.readers {
			d, err := p.via(value)
			if err != nil {
				log.Errorln(err)
				return
			}
			out = append(out, delivery{c, d})
		}
	} else {
		if c, ok := p.readers[r]; ok {
			if p.log {
				log.Debug("%s", fmt.Sprintf("pipe %v: %v", p.name, strings.TrimSpace(value)))
			}
			d, err := p.via(value)
			if err != nil {
				log.Errorln(err)
				return
			}
			p.last = value
			out = append(out, delivery{c, d})
		}
	}

	// tally the messages
	p.numMessages += 1
}

// Return a slice of strings, split on whitespace, not unlike strings.Fields(),
// except that quoted fields are grouped.
//
//	Example: a b "c d"
//	will return: ["a", "b", "c d"]
//
// It returns errOpenField, and the fields before the quote, for a quoted field
// that no later quote ends, or that ends inside its first word. The next word
// with a quote ends an open field.
func fieldsQuoteEscape(c string, input string) ([]string, error) {
	log.Debug("fieldsQuoteEscape splitting on %v: %v", c, input)
	f := strings.Fields(input)
	var ret []string
	trace := false
	temp := ""

	for _, v := range f {
		if trace {
			if strings.Contains(v, c) {
				trace = false
				temp += " " + trimQuote(c, v)
				ret = append(ret, temp)
			} else {
				temp += " " + v
			}
		} else if strings.Contains(v, c) {
			temp = trimQuote(c, v)
			if strings.Count(v, c)%2 != 0 {
				trace = true
			} else if strings.HasSuffix(v, c) {
				// special case, single word like 'foo'
				ret = append(ret, temp)
			} else {
				return ret, errOpenField
			}
		} else {
			ret = append(ret, v)
		}
	}
	log.Debug("generated: %#v", ret)
	if trace {
		return ret, errOpenField
	}
	return ret, nil
}

func trimQuote(c string, input string) string {
	if c == "" {
		log.Errorln("cannot trim empty space")
		return ""
	}
	var ret string
	for _, v := range input {
		if v != rune(c[0]) {
			ret += string(v)
		}
	}
	return ret
}
