// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package gonetflow

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	TCP                = 6
	UDP                = 17
	NETFLOW_HEADER_LEN = 24
	NETFLOW_RECORD_LEN = 48
	BUFFER_DEPTH       = 1024
	UDP_BUFFER_DEPTH   = 65536
)

type Mode int

const (
	RAW Mode = iota
	ASCII
)

type Netflow struct {
	port          int
	conn          *net.UDPConn
	mu            sync.Mutex // guards writers and stopped; held while sending (non-blocking) so a channel is never closed mid-send
	writers       map[string]*writer
	stopped       bool // set by Stop
	statFlows     uint64
	statBytes     uint64
	statPackets   uint64
	statNFBytes   uint64
	statNFRecords uint64
}

// ErrNoWriter is returned by RemoveWriter for a writer that is not in use.
var ErrNoWriter = errors.New("does not exist")

// errStopped is the error of a writer that starts after Stop.
var errStopped = errors.New("netflow object is stopped")

// closeLimit is how long a removed writer can write the rest of its queue. A
// write to a FIFO or a socket that nobody reads has no end without it. Tests
// replace it.
var closeLimit = 5 * time.Second

// output is the file or the connection of a writer.
type output interface {
	io.WriteCloser
	SetWriteDeadline(time.Time) error
}

type writer struct {
	c       chan *Packet
	out     output
	release func()        // runs after out is closed, can be nil
	done    chan struct{} // closed when out is closed

	mu  sync.Mutex // guards err
	err error      // the first error of out
}

// failure returns the first error of the output of w, or nil.
func (w *writer) failure() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.err
}

type Packet struct {
	Header  *Header
	Records []*Record
	Raw     []byte
}

type Header struct {
	Version   int
	Count     int
	Uptime    uint32
	EpochSec  uint32
	EpochNsec uint32
	Sequence  int32
}

type Record struct {
	Src        net.IP
	Dst        net.IP
	Nexthop    net.IP
	Input      uint
	Output     uint
	NumPackets uint32
	NumOctets  uint32
	First      uint32
	Last       uint32
	SrcPort    int
	DstPort    int
	Protocol   int
	ToS        int
	SrcAS      int
	DstAS      int
}

func (m Mode) String() string {
	switch m {
	case ASCII:
		return "ascii"
	case RAW:
		return "raw"
	}

	return "???"
}

func (p Packet) GoString() string {
	var ret string
	for _, r := range p.Records {
		offsetFirst := int64(p.Header.Uptime) - int64(r.First)
		offsetLast := int64(p.Header.Uptime) - int64(r.Last)
		f := (((int64(p.Header.EpochSec) * 1000) - offsetFirst) * 1000000) + int64(p.Header.EpochNsec)
		l := (((int64(p.Header.EpochSec) * 1000) - offsetLast) * 1000000) + int64(p.Header.EpochNsec)
		start := time.Unix(0, f)
		stop := time.Unix(0, l)
		ret += fmt.Sprintf("%v\t%v\t%v\t%v:%v\t<->\t%v:%v\t%v\t%v\n", start.Format(time.RFC3339), stop.Sub(start), r.Protocol, r.Src, r.SrcPort, r.Dst, r.DstPort, r.NumPackets, r.NumOctets)
	}
	return ret
}

// NewNetflow returns a netflow object listening on port Netflow.Port. It listens
// on all addresses of the host. This is intended: an exporter on another host can
// send its records to it.
func NewNetflow() (*Netflow, int, error) {
	log.Debugln("NewNetflow")
	nf := &Netflow{
		writers: make(map[string]*writer),
	}

	conn, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		return nil, -1, err
	}
	nf.conn = conn

	addr := nf.conn.LocalAddr()
	f := strings.SplitAfter(addr.String(), ":")
	if len(f) < 2 {
		return nil, -1, fmt.Errorf("invalid LocalAddr %v", addr)
	}
	p, err := strconv.Atoi(f[len(f)-1])
	if err != nil {
		return nil, -1, err
	}

	go nf.reader()

	nf.port = p

	return nf, p, nil
}

func (nf *Netflow) GetPort() int {
	return nf.port
}

// stop and exit the reader goroutine for this object. Stop also stops the
// writers. It waits until each file is closed and returns the errors of the
// files. No writer can start after it.
func (nf *Netflow) Stop() error {
	log.Debugln("Stop")
	nf.mu.Lock()
	nf.stopped = true
	var writers []*writer
	for k, w := range nf.writers {
		nf.unregisterWriter(k)
		writers = append(writers, w)
	}
	nf.mu.Unlock()
	nf.conn.Close()

	var errs []error
	for _, w := range writers {
		errs = append(errs, w.wait())
	}
	return errors.Join(errs...)
}

// Date flow start          Duration Proto      Src IP Addr:Port           Dst IP Addr:Port   Out Pkt   In Pkt Out Byte  In Byte Flows
// Summary: total flows: 290, total bytes: 24.5 G, total packets: 17.1 M, avg bps: 1493, avg pps: 0, avg bpp: 1436
// Time window: 2014-04-20 16:43:25 - 2010-04-13 01:09:07
// Total flows processed: 290, Blocks skipped: 0, Bytes read: 15108
// Sys: 0.000s flows/second: 0.0        Wall: 0.000s flows/second: 665137.6

func (nf *Netflow) GetStats() string {
	log.Debugln("GetStats")

	var o bytes.Buffer
	w := new(tabwriter.Writer)
	w.Init(&o, 5, 0, 1, ' ', 0)
	fmt.Fprintln(&o, "Netflow summary:")
	fmt.Fprintf(w, "\tTotal flows:\t%v\n", nf.statFlows)
	fmt.Fprintf(w, "\tTotal bytes:\t%v\n", nf.statBytes)
	fmt.Fprintf(w, "\tTotal packets:\t%v\n", nf.statPackets)
	fmt.Fprintf(w, "\tTotal netflow monitor bytes:\t%v\n", nf.statNFBytes)
	fmt.Fprintf(w, "\tTotal netflow monitor records:\t%v\n", nf.statNFRecords)
	w.Flush()
	return o.String()
}

func (nf *Netflow) NewSocketWriter(network string, server string, mode Mode) error {
	log.Debugln("NewSocketWriter")
	name := fmt.Sprintf("%v:%v", network, server)
	if nf.hasWriter(name) {
		return writerExists(name)
	}

	conn, err := net.Dial(network, server)
	if err != nil {
		return err
	}

	return nf.startWriter(name, conn, mode, false, nil)
}

// NewFileWriter starts a writer to a new file. release, when it is not nil, runs
// after the writer closed the file. It does not run when NewFileWriter returns an
// error.
func (nf *Netflow) NewFileWriter(filename string, mode Mode, compress bool, release func()) error {
	log.Debugln("NewFileWriter")
	if nf.hasWriter(filename) {
		return writerExists(filename)
	}

	f, err := os.Create(filename)
	if err != nil {
		return err
	}

	return nf.startWriter(filename, f, mode, compress, release)
}

func writerExists(name string) error {
	return fmt.Errorf("netflow writer %v already exists", name)
}

// startWriter registers a writer to out and starts it. It closes out when it
// cannot register the writer.
func (nf *Netflow) startWriter(name string, out output, mode Mode, compress bool, release func()) error {
	w := &writer{c: make(chan *Packet, BUFFER_DEPTH), out: out, release: release, done: make(chan struct{})}
	if err := nf.registerWriter(name, w); err != nil {
		out.Close()
		return err
	}

	go w.run(name, mode, compress)

	return nil
}

// run writes the packets of the queue until the queue is closed, then closes
// the output. It logs the first error.
func (w *writer) run(name string, mode Mode, compress bool) {
	defer close(w.done)

	keep := func(err error) {
		w.mu.Lock()
		defer w.mu.Unlock()

		if w.err == nil {
			w.err = err
		}
	}

	var dst io.Writer = w.out
	var gz *gzip.Writer
	if compress {
		log.Debugln("using compression")
		gz = gzip.NewWriter(w.out)
		dst = gz
	}

	for p := range w.c {
		data := p.Raw
		if mode == ASCII {
			data = []byte(p.GoString())
		}
		_, err := dst.Write(data)
		keep(err)
	}

	if gz != nil {
		keep(gz.Close())
	}
	keep(w.out.Close())
	if w.release != nil {
		w.release()
	}

	if err := w.failure(); err != nil {
		log.Error("netflow writer %v: %v", name, err)
	}
}

// wait waits until the file of a removed writer is closed and returns its first
// error. It does not wait for a socket, because the remote host can stop reading.
func (w *writer) wait() error {
	if _, ok := w.out.(*os.File); !ok {
		return nil
	}

	<-w.done
	return w.failure()
}

// RemoveWriter stops the writer of path. For a file, it waits until the file
// is closed and returns the first error of its writes.
func (nf *Netflow) RemoveWriter(path string) error {
	log.Debug("RemoveWriter %v", path)
	nf.mu.Lock()
	w, ok := nf.writers[path]
	if ok {
		nf.unregisterWriter(path)
	}
	nf.mu.Unlock()

	if !ok {
		return fmt.Errorf("netflow writer %v %w", path, ErrNoWriter)
	}

	return w.wait()
}

// WriterError returns the first error of the writer of path, or nil. It returns
// ErrNoWriter when path has no writer, for example after Stop.
func (nf *Netflow) WriterError(path string) error {
	nf.mu.Lock()
	w, ok := nf.writers[path]
	nf.mu.Unlock()

	if !ok {
		return fmt.Errorf("netflow writer %v %w", path, ErrNoWriter)
	}

	return w.failure()
}

// HasWriter returns true if we have any writers
func (nf *Netflow) HasWriter() bool {
	nf.mu.Lock()
	defer nf.mu.Unlock()
	return len(nf.writers) > 0
}

func (nf *Netflow) hasWriter(path string) bool {
	nf.mu.Lock()
	defer nf.mu.Unlock()
	_, ok := nf.writers[path]
	return ok
}

// unregisterWriter requires nf.mu held.
func (nf *Netflow) unregisterWriter(path string) {
	log.Debug("unregisterWriter %v", path)
	w := nf.writers[path]
	close(w.c)
	w.out.SetWriteDeadline(time.Now().Add(closeLimit)) // a regular file has no deadline
	delete(nf.writers, path)
}

// registerWriter adds w. It returns an error when nf is stopped or path has a
// writer.
func (nf *Netflow) registerWriter(path string, w *writer) error {
	log.Debug("registerWriter %v", path)
	nf.mu.Lock()
	defer nf.mu.Unlock()
	if nf.stopped {
		return fmt.Errorf("netflow writer %v: %w", path, errStopped)
	}
	if _, ok := nf.writers[path]; ok {
		return writerExists(path)
	}
	nf.writers[path] = w
	return nil
}

func (nf *Netflow) reader() {
	var b = make([]byte, UDP_BUFFER_DEPTH)
	for {
		n, _, err := nf.conn.ReadFromUDP(b)
		if err != nil {
			if strings.Contains(err.Error(), "closed") {
				return
			}
			log.Errorln(err)
			continue
		}
		p, err := nf.process(n, b)
		if err != nil {
			log.Errorln(err)
			continue
		}
		// never block while holding mu: a writer stalled on a collector that
		// stopped reading would hang RemoveWriter and Stop. Netflow arrives
		// over UDP and is already lossy, so drop the packet for a full queue.
		nf.mu.Lock()
		for _, v := range nf.writers {
			select {
			case v.c <- p:
			default:
			}
		}
		nf.mu.Unlock()
	}
}

func (nf *Netflow) process(n int, b []byte) (*Packet, error) {
	if int(b[1]) != 5 {
		return nil, fmt.Errorf("invalid netflow record version %v", int(b[1]))
	}
	if (n-NETFLOW_HEADER_LEN)%NETFLOW_RECORD_LEN != 0 {
		return nil, fmt.Errorf("invalid packet size %v", n)
	}
	numRecords := (n - NETFLOW_HEADER_LEN) / NETFLOW_RECORD_LEN

	p := &Packet{
		Header: DecodeHeader(b),
		Raw:    append([]byte(nil), b[:n]...), // reader reuses b
	}

	for i := 0; i < numRecords; i++ {
		offset := (i * NETFLOW_RECORD_LEN) + NETFLOW_HEADER_LEN
		c := b[offset:]

		r := DecodeRecord(c)
		p.Records = append(p.Records, r)

		nf.statBytes += uint64(r.NumOctets)
		nf.statPackets += uint64(r.NumPackets)
	}

	nf.statFlows += uint64(p.Header.Count)
	nf.statNFBytes += uint64(n)
	nf.statNFRecords += uint64(len(p.Records))

	return p, nil
}

func DecodeHeader(b []byte) *Header {
	return &Header{
		Version:   int(b[0])<<8 + int(b[1]),
		Count:     int(b[2])<<8 + int(b[3]),
		Sequence:  (int32(b[16]) << 24) + (int32(b[17]) << 16) + (int32(b[18]) << 8) + (int32(b[19])),
		Uptime:    (uint32(b[4]) << 24) + (uint32(b[5]) << 16) + (uint32(b[6]) << 8) + (uint32(b[7])),
		EpochSec:  (uint32(b[8]) << 24) + (uint32(b[9]) << 16) + (uint32(b[10]) << 8) + (uint32(b[11])),
		EpochNsec: (uint32(b[12]) << 24) + (uint32(b[13]) << 16) + (uint32(b[14]) << 8) + (uint32(b[15])),
	}
}

func DecodeRecord(b []byte) *Record {
	return &Record{
		Src:        net.IP([]byte{b[0], b[1], b[2], b[3]}),
		Dst:        net.IP([]byte{b[4], b[5], b[6], b[7]}),
		Nexthop:    net.IP([]byte{b[8], b[9], b[10], b[11]}),
		Input:      (uint(b[12]) << 8) + uint(b[13]),
		Output:     (uint(b[14]) << 8) + uint(b[15]),
		NumPackets: (uint32(b[16]) << 24) + (uint32(b[17]) << 16) + (uint32(b[18]) << 8) + (uint32(b[19])),
		NumOctets:  (uint32(b[20]) << 24) + (uint32(b[21]) << 16) + (uint32(b[22]) << 8) + (uint32(b[23])),
		First:      (uint32(b[24]) << 24) + (uint32(b[25]) << 16) + (uint32(b[26]) << 8) + (uint32(b[27])),
		Last:       (uint32(b[28]) << 24) + (uint32(b[29]) << 16) + (uint32(b[30]) << 8) + (uint32(b[31])),
		SrcPort:    (int(b[32]) << 8) + int(b[33]),
		DstPort:    (int(b[34]) << 8) + int(b[35]),
		Protocol:   int(b[38]),
		ToS:        int(b[39]),
		SrcAS:      (int(b[40]) << 8) + int(b[41]),
		DstAS:      (int(b[42]) << 8) + int(b[43]),
	}
}
