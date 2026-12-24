// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package iomeshage

import (
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"maps"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const (
	MAX_ATTEMPTS = 3
	QUEUE_LEN    = 3

	// maxParts is the most parts that a node can report for a file: 40 TiB
	maxParts = 1 << 22
)

// mesh is what iomeshage needs from a meshage node.
type mesh interface {
	Name() string
	Mesh() map[string][]string
	Set(recipients []string, body interface{}) ([]string, error)
	Broadcast(body interface{}) ([]string, error)
}

// IOMeshage object, which must have a base path to serve files on and a
// meshage node.
type IOMeshage struct {
	base      string                // base path for serving files
	node      mesh                  // meshage node to use
	Messages  chan *meshage.Message // Incoming messages from meshage
	drainLock sync.RWMutex
	queue     chan bool
	rand      *rand.Rand

	head string // node to prioritize getting files from (if set), needs hash
	hash bool   // file hashing enabled

	// transferLock guards transfers
	transferLock sync.RWMutex
	transfers    map[string]*Transfer // current transfers

	// waiters are the live waiters, see AddWaiter. Guarded by transferLock.
	waiters map[*Waiter]struct{}

	// tidLock guards TIDs
	tidLock sync.Mutex
	TIDs    map[int64]*transaction // transfer ID -> transaction

	// hashLock guards hashes
	hashLock sync.RWMutex
	hashes   map[string]string
}

// transaction carries the responses to one request. The requester closes done
// when it takes no more of them.
type transaction struct {
	c    chan *Message
	done chan struct{}
}

// Transfer describes an in-flight transfer.
type Transfer struct {
	Dir      string         // temporary directory hold the file parts
	Filename string         // file name
	Parts    map[int64]bool // completed parts
	NumParts int            // total number of parts for this file
	Inflight int64          // currently in-flight part, -1 if none
	Queued   bool
}

var (
	// ErrInFlight is the error returned when getting a file that is already being
	// transferred to this node.
	ErrInFlight = errors.New("file already in flight")

	// ErrNotFound is the error returned when no node on the mesh has a file.
	ErrNotFound = errors.New("file not found")

	// errPatternName is the error for a listed file that cannot be named,
	// because its name is a pattern that matches other files.
	errPatternName = errors.New("the name is a pattern that matches other files")

	// errLinkedDir is the error for a listed file that is a link to a directory.
	// get does not follow a second list.
	errLinkedDir = errors.New("the name is a link to a directory")

	// errSilent is the error when no node that answered has a file, but a node
	// that did not answer can have it.
	errSilent = errors.New("timeout")

	timeout = time.Duration(30 * time.Second)

	// retrySleep waits before another attempt to get a part. It is a variable
	// only so that tests can replace it.
	retrySleep = func() { time.Sleep(timeout) }

	// watchDelay is how long assembleParts waits before it moves a file into
	// place. It is a variable only so that tests can shorten it.
	watchDelay = 500 * time.Millisecond
)

// transferPrefix is the name prefix of the temporary directories, directly
// below the base directory, that hold the parts of in-flight transfers.
const transferPrefix = "transfer_"

// New returns a new iomeshage object service base directory via meshage
func New(base string, node mesh, head string, hash bool) (*IOMeshage, error) {
	return newIOMeshage(base, node, head, hash)
}

func newIOMeshage(base string, node mesh, head string, hash bool) (*IOMeshage, error) {
	base = filepath.Clean(base)

	// hashes are keyed by absolute path, which a relative base would break
	if abs, err := filepath.Abs(base); err == nil {
		base = abs
	}

	// without hashes, a node cannot compare its files with those of the head node
	if !hash {
		head = ""
	}

	log.Debug("new iomeshage node on base %v", base)

	if err := os.MkdirAll(base, 0755); err != nil {
		return nil, err
	}

	r := &IOMeshage{
		base:      base,
		node:      node,
		Messages:  make(chan *meshage.Message, 1024),
		TIDs:      make(map[int64]*transaction),
		transfers: make(map[string]*Transfer),
		waiters:   make(map[*Waiter]struct{}),
		queue:     make(chan bool, QUEUE_LEN),
		rand:      rand.New(rand.NewSource(time.Now().UnixNano())),
		head:      head,
		hash:      hash,
		hashes:    make(map[string]string),
	}

	if hash {
		go r.startHasher()
	}

	go r.handleMessages()

	return r, nil
}

// info asks the other nodes about file. When a node that has the file answers,
// a node that does not answer gives only a warning, unless it is the head node.
// info adds the nodes that do not answer to silent, and does not wait for the
// nodes that are in silent already. When no node that answered has the file and
// silent has a node, the error is errSilent.
func (iom *IOMeshage) info(file string, silent map[string]bool) (*Files, error) {
	TID, c := iom.newTID()
	defer iom.unregisterTID(TID)

	m := &Message{
		From:     iom.node.Name(),
		Type:     TYPE_INFO,
		Filename: file,
		TID:      TID,
	}

	recipients, err := iom.node.Broadcast(m)
	if err != nil {
		return nil, err
	}

	if log.WillLog(log.DEBUG) {
		log.Debug("sent info request to %v nodes", len(recipients))
	}

	info := NewFiles(iom.head, iom.hash)

	waiting := make(map[string]bool)
	for _, name := range recipients {
		if !silent[name] {
			waiting[name] = true
		}
	}

	answered := make(map[string]bool)
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	// wait for a response of each node, or a timeout
	for len(waiting) > 0 {
		select {
		case resp := <-c:
			if log.WillLog(log.DEBUG) {
				log.Debugln("got response: ", resp)
			}

			// a node sends one answer to a request
			if answered[resp.From] {
				log.Debug("dropping another answer about %v from %v", file, resp.From)
				continue
			}
			answered[resp.From] = true

			// only progress starts the wait again, or a node could hold it open
			if waiting[resp.From] {
				delete(waiting, resp.From)
				timer.Reset(timeout)
			}

			if resp.ACK {
				if log.WillLog(log.DEBUG) {
					log.Debugln("got info from: ", resp.From)
				}

				if err := checkInfo(file, resp); err != nil {
					log.Error("dropping info about %v from %v: %v", file, resp.From, err)
					continue
				}

				info.add(resp)
			}
		case <-timer.C:
			// only the hash of the head node tells which version to use
			if waiting[info.head] {
				return nil, fmt.Errorf("timeout")
			}

			maps.Copy(silent, waiting)
			if len(info.messages()) > 0 {
				names := slices.Sorted(maps.Keys(waiting))
				log.Warn("no answer about %v from %v, using the answers of the other nodes", file, strings.Join(names, ", "))
			}
			clear(waiting)
		}
	}

	if len(info.messages()) == 0 && len(silent) > 0 {
		return nil, errSilent
	}

	return info, nil
}

// checkInfo returns an error if resp cannot be the answer of a node to an info
// request for file.
func checkInfo(file string, resp *Message) error {
	if resp.Filename != file {
		return fmt.Errorf("the answer is about %q", resp.Filename)
	}
	if resp.Part < 0 || resp.Part > maxParts {
		return fmt.Errorf("invalid number of parts: %v", resp.Part)
	}
	// a node sends only the permission bits: refuse setuid and the like
	if resp.Perm != resp.Perm.Perm() {
		return fmt.Errorf("invalid permissions: %v", resp.Perm)
	}

	return nil
}

// search the mesh for the file/glob/directory, returning a slice of string
// matches. The search includes local matches.
func (iom *IOMeshage) Info(file string) []string {
	var ret []string

	// search locally
	files, _ := iom.List(file, true)
	for _, file := range files {
		ret = append(ret, iom.Rel(file))
	}

	// search the mesh
	TID, c := iom.newTID()
	defer iom.unregisterTID(TID)

	m := &Message{
		From:     iom.node.Name(),
		Type:     TYPE_INFO,
		Filename: file,
		TID:      TID,
	}
	recipients, err := iom.node.Broadcast(m)
	if err != nil {
		log.Errorln(err)
		return nil
	}
	if log.WillLog(log.DEBUG) {
		log.Debug("sent info request to %v nodes", len(recipients))
	}

	// wait for n responses, or a timeout
	for i := 0; i < len(recipients); i++ {
		select {
		case resp := <-c:
			if log.WillLog(log.DEBUG) {
				log.Debugln("got response: ", resp)
			}
			if resp.ACK {
				if log.WillLog(log.DEBUG) {
					log.Debugln("got info from: ", resp.From)
				}
				if len(resp.Glob) == 0 {
					// exact match unless the exact match is the original glob
					if !strings.Contains(resp.Filename, "*") {
						ret = append(ret, resp.Filename)
					}
				} else {
					ret = append(ret, resp.Glob...)
				}
			}
		case <-time.After(timeout):
			log.Warn("no answer about %v from %v of %v nodes, using the other answers", file, len(recipients)-i, len(recipients))
			return ret
		}
	}

	return ret
}

// Retrieve a file from the shortest path node that has it. Get blocks until
// the file transfer begins or errors out. If the file specified is a
// directory, the entire directory will be recursively transferred. If the file
// already exists on this node, Get will return immediately with no error.
func (iom *IOMeshage) Get(file string) error {
	return iom.get(file, false, make(map[string]bool))
}

// get is Get. listed is true for a name from the list that a node sent for a
// glob or a directory. It names one file, so get does not follow a second list:
// a file named "a*" would ask for itself with no end. silent has the nodes that
// did not answer, so that a directory does not wait for them for each file.
func (iom *IOMeshage) get(file string, listed bool, silent map[string]bool) error {
	// Short-circuit this entire process if there's only one node in the mesh,
	// since the only node in the mesh will always have all the files.
	if len(iom.node.Mesh()) == 1 {
		return nil
	}

	var exists bool

	// If this is a file, and it currently exists locally on disk, and we're not
	// in -headnode mode, then don't attempt to get the file from the mesh.
	fi, err := os.Stat(filepath.Join(iom.base, file))
	if err != nil || fi.IsDir() {
		// a transfer writes to the clean path, so look there too
		fi, err = os.Stat(iom.cleanPath(file))
	}
	if err == nil && !fi.IsDir() {
		if iom.head == "" {
			return nil
		}

		exists = true
	}

	// is this file already in flight?
	iom.transferLock.RLock()
	_, ok := iom.transfers[file]
	iom.transferLock.RUnlock()

	if ok {
		return ErrInFlight
	}

	info, err := iom.info(file, silent)
	if err != nil {
		return err
	}
	if len(info.messages()) == 0 {
		return fmt.Errorf("get %v: %w", file, ErrNotFound)
	}

	inflight := make(map[string]bool)
	var missing error  // of a listed file that no node can send
	var again []string // listed files that only a silent node can have

	for _, v := range info.messages() {
		// is this a single file or a directory/blob?
		if len(v.Glob) == 0 {
			if _, ok := inflight[v.Filename]; ok {
				continue
			}

			use, ok := info.use(v.Filename, iom.getHash(v.Filename), exists)
			if !ok { // should never happen since this isn't a glob
				log.Error("unable to determine where to get file %s from", v.Filename)
				continue
			}

			if use == nil {
				log.Info("local file %s has the correct hash", v.Filename)
				continue
			}

			log.Info("found file on node %v with %v parts", use.From, use.Part)

			// create a transfer object
			tdir, err := ioutil.TempDir(iom.base, transferPrefix)
			if err != nil {
				return err
			}

			transfer := &Transfer{
				Dir:      tdir,
				Filename: use.Filename,
				Parts:    make(map[int64]bool),
				NumParts: int(use.Part),
				Inflight: -1,
				Queued:   true,
			}

			// another Get can start this file while we run info()
			if !iom.startTransfer(transfer) {
				os.RemoveAll(tdir)
				return ErrInFlight
			}

			go iom.getParts(use)
			inflight[use.Filename] = true
		} else if listed {
			// this list matters only if no node sent the file
			if len(info.msgMap[file]) > 0 {
				continue
			}

			below := file + string(filepath.Separator)
			if slices.ContainsFunc(v.Glob, func(x string) bool { return strings.HasPrefix(x, below) }) {
				return fmt.Errorf("get %v: %w", file, errLinkedDir)
			}

			return fmt.Errorf("get %v: %w", file, errPatternName)
		} else {
			// call Get on each of the constituent files, queued in a random order

			// fisher-yates shuffle
			for i := int64(len(v.Glob)) - 1; i > 0; i-- {
				j := rand.Int63n(i + 1)
				t := v.Glob[j]
				v.Glob[j] = v.Glob[i]
				v.Glob[i] = t
			}

			for _, x := range v.Glob {
				if _, ok := inflight[x]; ok {
					continue
				}

				err := iom.get(x, true, silent)
				if errors.Is(err, errSilent) {
					again = append(again, x)
				} else if errors.Is(err, errPatternName) || errors.Is(err, errLinkedDir) || errors.Is(err, ErrNotFound) {
					// the other files can still arrive
					missing = err
				} else if err != nil && !errors.Is(err, ErrInFlight) {
					return err
				}
			}
		}
	}

	// a silent node can answer now, so wait for each of them one more time
	silent = make(map[string]bool)
	for _, x := range again {
		err := iom.get(x, true, silent)
		if errors.Is(err, errSilent) || errors.Is(err, errPatternName) || errors.Is(err, errLinkedDir) || errors.Is(err, ErrNotFound) {
			missing = err
		} else if err != nil && !errors.Is(err, ErrInFlight) {
			return err
		}
	}

	return missing
}

// Stream requests each part of the file in order, returning a channel to read
// the parts from. This does not store the file locally to avoid filling up the
// local disk.
func (iom *IOMeshage) Stream(file string) (chan []byte, error) {
	var exists bool

	// If this is a file, and it currently exists locally on disk, and we're not
	// in -headnode mode, then stream it.
	path := iom.cleanPath(file)
	fi, err := os.Stat(path)
	if err == nil && !fi.IsDir() {
		if iom.head == "" {
			return stream(path)
		}

		exists = true
	}

	info, err := iom.info(file, make(map[string]bool))
	if err != nil {
		return nil, err
	}
	if len(info.messages()) == 0 {
		return nil, fmt.Errorf("stream %v: %w", file, ErrNotFound)
	}

	use, ok := info.use(file, iom.getHash(file), exists)
	if !ok {
		return nil, errors.New("cannot stream a glob")
	}

	if use == nil {
		return stream(path)
	}

	out := make(chan []byte)

	go func() {
		defer close(out)

		if log.WillLog(log.DEBUG) {
			log.Debug("found file on node %v with %v parts", use.From, use.Part)
		}

		// get in line
		iom.queue <- true
		defer func() {
			<-iom.queue
		}()

		for i := int64(0); i < use.Part; i++ {
			data, err := iom.xfer(use, i)
			if err == nil {
				err = checkPart(i, data, use.Part)
			}
			if err != nil {
				log.Error("stream failed: %v", err)
				return
			}

			out <- data
		}
	}()

	return out, nil
}

// Get a file with msg.Part parts. getParts will randomize the order of the
// parts to maximize the distributed transfer behavior of iomeshage when used at
// scale.
func (iom *IOMeshage) getParts(msg *Message) {
	var err error
	defer func() { iom.destroyTempTransfer(msg.Filename, err) }()

	// corner case - empty file
	if msg.Part == 0 {
		fname := iom.cleanPath(msg.Filename)
		log.Debug("file %v has 0 parts, creating empty file", fname)

		err = touch(fname, msg.Perm)

		return
	}

	// create a random list of parts to grab
	var (
		parts   []int64
		i       int64
		lastErr error
	)

	for i = 0; i < msg.Part; i++ {
		parts = append(parts, i)
	}

	// fisher-yates shuffle
	for i = msg.Part - 1; i > 0; i-- {
		j := rand.Int63n(i + 1)
		t := parts[j]
		parts[j] = parts[i]
		parts[i] = t
	}

	// get in line
	iom.queue <- true
	defer func() {
		<-iom.queue
	}()

	iom.transferLock.Lock()
	iom.transfers[msg.Filename].Queued = false
	iom.transferLock.Unlock()

Outer:
	for _, p := range parts {
		// attempt to get this part up to MAX_ATTEMPTS attempts
		for attempt := 0; attempt < MAX_ATTEMPTS; attempt++ {
			if log.WillLog(log.DEBUG) {
				log.Debug("transferring filepart %v:%vattempt %v", msg.Filename, p, attempt)
			}

			if err := iom.getPart(msg, p); err != nil {
				log.Error("get filepart %v:%v failed: %v", msg.Filename, p, err)
				lastErr = err

				if attempt > 0 && attempt < MAX_ATTEMPTS-1 {
					// we're most likely issuing multiple attempts because of
					// heavy traffic, wait a bit for things to calm down
					retrySleep()
				}
				continue
			}

			// success
			continue Outer
		}

		iom.transferLock.RLock()
		if !iom.transfers[msg.Filename].Parts[p] {
			log.Error("could not transfer filepart %v:%v after %v attempts", msg.Filename, p, MAX_ATTEMPTS)
			iom.transferLock.RUnlock()
			err = fmt.Errorf("get %v: part %v failed after %v attempts: %w", msg.Filename, p, MAX_ATTEMPTS, lastErr)
			return
		}
		iom.transferLock.RUnlock()
	}

	log.Info("got all parts for %v", msg.Filename)

	// copy the parts into the whole file
	iom.transferLock.RLock()
	t := iom.transfers[msg.Filename]
	iom.transferLock.RUnlock()

	err = iom.assembleParts(msg, t)
}

// assembleParts copies the parts of a transfer into the whole file below the
// base directory.
func (iom *IOMeshage) assembleParts(msg *Message, t *Transfer) error {
	tfile, err := ioutil.TempFile(t.Dir, "cat_")
	if err != nil {
		return err
	}

	for i := int64(0); i < msg.Part; i++ {
		fname := fmt.Sprintf("%v/%v.part_%v", t.Dir, filepath.Base(msg.Filename), i)

		fpart, err := os.Open(fname)
		if err != nil {
			tfile.Close()
			return err
		}

		_, err = io.Copy(tfile, fpart)
		fpart.Close()
		if err != nil {
			tfile.Close()
			return err
		}
	}

	name := tfile.Name()
	tfile.Close()

	// create subdirectories
	fullPath := iom.cleanPath(msg.Filename)

	if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
		return err
	}

	// Give the file system watcher time to start watching the directory (if it's
	// not already) before moving the file into it.
	time.Sleep(watchDelay)

	// Set the permissions first. If Chmod fails, no file reaches fullPath.
	log.Debug("changing permissions: %v %v", name, msg.Perm)

	if err := os.Chmod(name, msg.Perm); err != nil {
		return err
	}

	return os.Rename(name, fullPath)
}

// startTransfer registers t as in flight. It returns false and changes nothing
// if the file is already in flight. The waiters forget an earlier failure of
// the same file, because the new transfer replaces it.
func (iom *IOMeshage) startTransfer(t *Transfer) bool {
	iom.transferLock.Lock()
	defer iom.transferLock.Unlock()

	if _, ok := iom.transfers[t.Filename]; ok {
		return false
	}

	iom.transfers[t.Filename] = t
	for w := range iom.waiters {
		delete(w.errs, t.Filename)
	}

	return true
}

// Remove a temporary transfer directory and any transferred parts. If the
// transfer failed, give err to each live waiter of the file.
func (iom *IOMeshage) destroyTempTransfer(filename string, err error) {
	iom.transferLock.RLock()
	t, ok := iom.transfers[filename]
	iom.transferLock.RUnlock()
	if !ok {
		log.Errorln("could not access transfer object!")
		return
	}

	iom.drainLock.Lock()
	defer iom.drainLock.Unlock()
	if rmErr := os.RemoveAll(t.Dir); rmErr != nil {
		log.Errorln(rmErr)
	}
	if err != nil {
		// file get does not wait for the transfer, so log the error too
		log.Error("transfer of %v failed: %v", filename, err)
	}

	iom.transferLock.Lock()
	delete(iom.transfers, filename)
	if err != nil {
		for w := range iom.waiters {
			if w.Matches(filename) {
				w.errs[filename] = err
			}
		}
	}
	iom.transferLock.Unlock()
}

// transferMatches reports whether the transfer name is one that Get starts for
// file: file itself, a match of the glob file, or a file below a directory that
// is one of these. The directory "." holds every file. If literal is true, file
// is not a glob.
func transferMatches(name, file string, literal bool) bool {
	name, file = filepath.Clean(name), filepath.Clean(file)
	if file == "." {
		return true
	}

	for p := name; p != filepath.Dir(p); p = filepath.Dir(p) {
		if p == file {
			return true
		}
		if literal {
			continue
		}
		if ok, err := filepath.Match(file, p); err == nil && ok {
			return true
		}
	}

	return false
}

// Waiter collects the errors of the transfers that fail while it waits for a
// file or a directory. A transfer that failed looks like a success to a
// waiter that only checks Status, so the waiter must ask Err.
type Waiter struct {
	iom  *IOMeshage
	path string
	// literal is true if path is a local file, for which Get starts no transfer.
	// Its name can also be a glob that matches other files.
	literal bool
	errs    map[string]error // guarded by iom.transferLock
	once    sync.Once
}

// AddWaiter registers a waiter of file, a file or a directory. Until Release,
// the waiter collects the errors of the failed transfers of file, or of the
// files below it. Call it before Get, so that no failure comes too early.
func (iom *IOMeshage) AddWaiter(file string) *Waiter {
	w := &Waiter{iom: iom, path: file, errs: make(map[string]error)}
	if iom.head == "" {
		fi, err := os.Stat(iom.cleanPath(file))
		w.literal = err == nil && !fi.IsDir()
	}

	iom.transferLock.Lock()
	defer iom.transferLock.Unlock()

	iom.waiters[w] = struct{}{}

	return w
}

// Release stops the collection. It is safe to call more than once.
func (w *Waiter) Release() {
	w.once.Do(func() {
		w.iom.transferLock.Lock()
		defer w.iom.transferLock.Unlock()

		delete(w.iom.waiters, w)
	})
}

// Matches reports whether the waiter waits for the transfer of the file name.
func (w *Waiter) Matches(name string) bool {
	return transferMatches(name, w.path, w.literal)
}

// Err returns the errors of the failed transfers that the waiter collected,
// or nil. A new transfer of a file clears its earlier error. Call it after the
// transfers are no longer in Status.
func (w *Waiter) Err() error {
	w.iom.transferLock.RLock()
	defer w.iom.transferLock.RUnlock()

	var names []string
	for name := range w.errs {
		names = append(names, name)
	}
	sort.Strings(names)

	var errs []error
	for _, name := range names {
		errs = append(errs, w.errs[name])
	}

	return errors.Join(errs...)
}

func (iom *IOMeshage) getPart(msg *Message, p int64) error {
	// did I already get this part via another node's request?
	iom.transferLock.Lock()
	if iom.transfers[msg.Filename].Parts[p] {
		iom.transferLock.Unlock()
		return nil
	}
	iom.transfers[msg.Filename].Inflight = p
	iom.transferLock.Unlock()

	// transfer the part from a specific node
	data, err := iom.xfer(msg, p)
	if err != nil {
		return err
	}
	if err := checkPart(p, data, msg.Part); err != nil {
		return err
	}

	iom.transferLock.Lock()
	defer iom.transferLock.Unlock()

	t, ok := iom.transfers[msg.Filename]
	if !ok {
		return fmt.Errorf("ghost transfer of %v:%v finished", msg.Filename, p)
	}

	outfile := fmt.Sprintf("%v/%v.part_%v", t.Dir, filepath.Base(msg.Filename), p)

	if err := ioutil.WriteFile(outfile, data, 0664); err != nil {
		return err
	}

	t.Parts[p] = true

	return nil
}

// checkPart returns an error if data cannot be part p of a file with numParts
// parts. Every part but the last is exactly PART_SIZE bytes long.
func checkPart(p int64, data []byte, numParts int64) error {
	n := len(data)

	switch {
	case p < 0 || p >= numParts:
		return fmt.Errorf("part %v out of range [0, %v)", p, numParts)
	case n == 0 || n > PART_SIZE:
		return fmt.Errorf("part %v has invalid length %v", p, n)
	case p < numParts-1 && n != PART_SIZE:
		return fmt.Errorf("part %v is %v bytes, expected %v", p, n, PART_SIZE)
	}

	return nil
}

// xfer returns a part of the file read requested from a remote node.
func (iom *IOMeshage) xfer(msg *Message, part int64) ([]byte, error) {
	TID, c := iom.newTID()
	defer iom.unregisterTID(TID)

	m := &Message{
		From:     iom.node.Name(),
		Type:     TYPE_XFER,
		Filename: msg.Filename,
		TID:      TID,
		Part:     part,
	}
	if _, err := iom.node.Set([]string{msg.From}, m); err != nil {
		return nil, err
	}

	// wait for a response, or a timeout
	select {
	case resp := <-c:
		if log.WillLog(log.DEBUG) {
			log.Debugln("got part: ", resp.Part)
		}
		if resp.ACK {
			if log.WillLog(log.DEBUG) {
				log.Debugln("got part from: ", resp.From)
			}

			return resp.Data, nil
		}

		return nil, fmt.Errorf("received NACK from xfer node")
	case <-time.After(timeout):
		return nil, fmt.Errorf("timeout")
	}
}

// Check iom messages that are routing through us in case it's a filepart that
// we're also looking for. If so, write it out. The message mux for meshage
// should call this.
func (iom *IOMeshage) MITM(m *Message) {
	if m.Type != TYPE_RESPONSE || !m.ACK || len(m.Data) == 0 {
		return
	}

	iom.transferLock.Lock()
	defer iom.transferLock.Unlock()
	if f, ok := iom.transfers[m.Filename]; ok {
		if f.Inflight == m.Part {
			return
		}
		if err := checkPart(m.Part, m.Data, int64(f.NumParts)); err != nil {
			log.Error("snooped filepart %v:%v: %v", f.Filename, m.Part, err)
			return
		}
		if !f.Parts[m.Part] {
			log.Debug("snooped filepart %v;%v", f.Filename, m.Part)
			outfile := fmt.Sprintf("%v/%v.part_%v", f.Dir, filepath.Base(f.Filename), m.Part)
			err := ioutil.WriteFile(outfile, m.Data, 0664)
			if err != nil {
				log.Errorln(err)
				return
			}
			f.Parts[m.Part] = true
		}
	}
}

// Status returns a deep copy of the in-flight file transfers
func (iom *IOMeshage) Status() []*Transfer {
	iom.transferLock.RLock()
	defer iom.transferLock.RUnlock()

	res := []*Transfer{}

	for _, t := range iom.transfers {
		t2 := new(Transfer)

		// Make shallow copies of all fields
		*t2 = *t

		// Make deep copies
		t2.Parts = make(map[int64]bool)
		for k, v := range t.Parts {
			t2.Parts[k] = v
		}

		res = append(res, t2)
	}

	return res
}
