// Copyright 2015-2023 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/minitunnel"
	"github.com/sandia-minimega/minimega/v2/internal/version"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

const PART_SIZE = 1024 * 100

var errClientTooOld = fmt.Errorf("miniccc client too old -- please update")

var errSerialReplaced = errors.New("replaced by a newer serial connection")

// ErrNoResponses is the error that GetResponse and GetClientResponses wrap for a
// command that no client responded to.
var ErrNoResponses = errors.New("no responses")

// ErrUnknownClient is the error that GetExitCode wraps for a client that is not
// connected.
var ErrUnknownClient = errors.New("no client")

type Server struct {
	// UseVMs controls whether ron uses VM callbacks or not (see ron.VM)
	UseVMs bool

	// conns stores connected but not necessarily active connections. Includes
	// serial connections.
	conns map[string]net.Conn
	// serials holds the ID of the newest serial monitor for each path
	serials  map[string]uint64
	serialID uint64
	// connsLock synchronizes access to conns, serials and serialID. Lock
	// order: connsLock before clientLock, never the reverse.
	connsLock sync.Mutex

	// listeners stores listening sockets. Includes unix domain sockets and TCP
	listeners map[string]net.Listener
	// listenersLock synchronizes access to listeners
	listenersLock sync.Mutex

	// commands stores commands that are still active and will be pushed to
	// matching clients.
	commands map[int]*Command // map of active commands
	// commandCounter is the next available command ID
	commandCounter int
	// commandSerial is the Serial of the last command. ClearCommands does
	// not reset it. It starts at the time the server started, so a new
	// server does not reuse the serials of an old one.
	commandSerial uint64
	// commandLock synchronizes access to commands and commandCounter
	commandLock sync.Mutex
	// routeLock keeps the command messages to one client in order, because
	// sendCommands writes them after it releases commandLock. Lock order:
	// routeLock before commandLock.
	routeLock sync.Mutex

	clients    map[string]*client // map of active clients, each of which have a running handler
	vms        map[string]VM      // map of uuid -> VM
	clientLock sync.Mutex         // lock for clients and vms
	autoUpdate bool

	// updateTimeout limits how long the server holds commands for a client
	// after it sends an update. Zero means UPDATE_TIMEOUT.
	updateTimeout time.Duration

	// handshakeTimeout limits the reads and the reply write of the handshake
	// of a new connection. Zero means CLIENT_EXPIRED seconds for the reads and
	// HEARTBEAT_RATE seconds for the write.
	handshakeTimeout time.Duration

	// redialDelay is how long DialSerial waits before it tries a serial port
	// again. Zero means CLIENT_RECONNECT_RATE seconds.
	redialDelay time.Duration

	// heartbeatRate is how often the server sends a heartbeat to a client. Zero
	// means HEARTBEAT_RATE seconds.
	heartbeatRate time.Duration

	// hashes caches the SHA-256 hashes of staged update binaries
	hashes   map[string]stagedHash
	hashLock sync.Mutex

	path string // path for serving files

	// subpath is an optional path parameter that will always be used when
	// writing responses and receiving files. When reading files, we check for
	// the file with and without the subpath (with first).
	subpath string

	lastBroadcast time.Time // watchdog time of last command list broadcast

	responses chan *Client // queue of incoming responses, consumed by the response processor
	// responsesClosed is true after Destroy closed responses. responsesLock is
	// held for reading during a send, so that Destroy does not close responses
	// at that time.
	responsesClosed bool
	responsesLock   sync.RWMutex

	handlerDone chan struct{} // closed when responseHandler returns

	stopReaper chan struct{} // closed by Destroy to stop clientReaper

	reaperRate   time.Duration // how often clientReaper checks for expired clients
	clientExpiry time.Duration // how long a client can go without a check-in

	plumber *miniplumber.Plumber

	// set to non-zero value by Server.Destroy
	isdestroyed uint64
}

// NewServer creates a ron server. Must call Listen* to actually allow ron to
// start accepting connections from clients.
func NewServer(path, subpath string, plumber *miniplumber.Plumber) (*Server, error) {
	return newServer(path, subpath, plumber, REAPER_RATE*time.Second, CLIENT_EXPIRED*time.Second)
}

// newServer creates a ron server that checks for expired clients every
// reaperRate and expires clients that do not check in within clientExpiry.
func newServer(path, subpath string, plumber *miniplumber.Plumber, reaperRate, clientExpiry time.Duration) (*Server, error) {
	s := &Server{
		UseVMs:        true,
		conns:         make(map[string]net.Conn),
		serials:       make(map[string]uint64),
		listeners:     make(map[string]net.Listener),
		commands:      make(map[int]*Command),
		clients:       make(map[string]*client),
		vms:           make(map[string]VM),
		path:          path,
		subpath:       subpath,
		lastBroadcast: time.Now(),
		responses:     make(chan *Client, 1024),
		handlerDone:   make(chan struct{}),
		stopReaper:    make(chan struct{}),
		reaperRate:    reaperRate,
		clientExpiry:  clientExpiry,
		plumber:       plumber,
		commandSerial: uint64(time.Now().UnixNano()),
	}

	// the response folder is created when the first response or file arrives
	if err := os.MkdirAll(s.path, 0775); err != nil {
		return nil, err
	}

	go s.responseHandler()
	go s.clientReaper()

	log.Info("registered new ron server: %v", filepath.Join(path, subpath))

	return s, nil
}

// SetAutoUpdate enables or disables miniccc binary updates on client connect.
func (s *Server) SetAutoUpdate(enabled bool) {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()
	s.autoUpdate = enabled
}

// AutoUpdate reports whether miniccc binary updates on client connect are
// enabled.
func (s *Server) AutoUpdate() bool {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()
	return s.autoUpdate
}

func (s *Server) Destroy() {
	if !atomic.CompareAndSwapUint64(&s.isdestroyed, 0, 1) {
		// already been destroyed once before
		return
	}

	// keep reaping while Destroy waits, so that silent clients expire
	if s.stopReaper != nil {
		defer close(s.stopReaper)
	}

	// close all the serial connections
	s.connsLock.Lock()
	for _, c := range s.conns {
		c.Close()
	}
	s.connsLock.Unlock()

	// stop all listeners
	s.listenersLock.Lock()
	listeners := len(s.listeners)
	for _, ln := range s.listeners {
		ln.Close()
	}
	s.listenersLock.Unlock()

	// wait for all the listeners to shutdown. We do this to prevent a race
	// where a new client has been accepted but for which the handler has not
	// started. By waiting until all the listeners have called their defer func to
	// delete the listener, we can guarantee that there will be
	for listeners > 0 {
		log.Info("waiting on %v listeners to shutdown", listeners)
		time.Sleep(100 * time.Millisecond)

		s.listenersLock.Lock()
		listeners = len(s.listeners)
		s.listenersLock.Unlock()
	}

	// close channel for responses, killing responseHandler. Have to wait until
	// all the clients disconnect, otherwise we could lose their last responses.
	for v := s.Clients(); v > 0; v = s.Clients() {
		log.Info("waiting on %v clients to disconnect", v)
		time.Sleep(5 * time.Second)
	}
	s.responsesLock.Lock()
	s.responsesClosed = true
	close(s.responses)
	s.responsesLock.Unlock()

	// wait for queued responses to be written before removing empty folders
	if s.handlerDone != nil {
		<-s.handlerDone
	}

	s.removeEmptyDirs()
}

// removeEmptyDirs removes the response folder and then the subpath folder if
// they are empty. It removes only folders below s.path, never s.path itself
// or a folder that is not empty.
func (s *Server) removeEmptyDirs() {
	for _, dir := range []string{s.responsePath(nil), filepath.Join(s.path, s.subpath)} {
		if !isSubdir(s.path, dir) {
			continue
		}

		if err := removeDirIfEmpty(dir); err != nil {
			log.Warn("unable to remove empty folder %v: %v", dir, err)
		}
	}
}

// isSubdir returns true if dir is below base and is not base itself.
func isSubdir(base, dir string) bool {
	rel, err := filepath.Rel(base, dir)
	if err != nil {
		return false
	}

	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// removeDirIfEmpty removes dir if it exists and is empty.
func removeDirIfEmpty(dir string) error {
	f, err := os.Open(dir)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}

	_, err = f.Readdirnames(1)
	f.Close()

	if err == nil {
		// dir is not empty
		return nil
	} else if err != io.EOF {
		return err
	}

	return os.Remove(dir)
}

// Listen starts accepting TCP connections on the specified port, accepting
// connections in a goroutine. Returns an error if the server is already
// listening on that port or if there was another error.
func (s *Server) Listen(port int) error {
	log.Info("listening on :%v", port)

	s.listenersLock.Lock()
	defer s.listenersLock.Unlock()

	addr := ":" + strconv.Itoa(port)

	if _, ok := s.listeners[addr]; ok {
		return fmt.Errorf("already listening on %v", addr)
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	s.listeners[addr] = ln
	go s.serve(addr, "", ln)

	return nil
}

// ListenUnix creates a unix domain socket at the given path and listens for
// incoming connections. ListenUnix returns on the successful creation of the
// socket, and accepts connections in a goroutine. If uuid is not empty, each
// client on the socket belongs to the VM with that UUID. Returns an error if the
// server is already listening on that path or if there was another error.
func (s *Server) ListenUnix(path, uuid string) error {
	log.Info("listening on `%v`", path)

	s.listenersLock.Lock()
	defer s.listenersLock.Unlock()

	if _, ok := s.listeners[path]; ok {
		return fmt.Errorf("already listening on %v", path)
	}

	u, err := net.ResolveUnixAddr("unix", path)
	if err != nil {
		return err
	}

	ln, err := net.ListenUnix("unix", u)
	if err != nil {
		return err
	}

	s.listeners[path] = ln
	go s.serve(path, uuid, ln)

	return nil
}

func (s *Server) redialInterval() time.Duration {
	if s.redialDelay > 0 {
		return s.redialDelay
	}
	return CLIENT_RECONNECT_RATE * time.Second
}

func (s *Server) heartbeatInterval() time.Duration {
	if s.heartbeatRate > 0 {
		return s.heartbeatRate
	}
	return HEARTBEAT_RATE * time.Second
}

// handshakeReadLimit is how long a new connection has to send its part of the
// handshake. A slow guest hashes its binary between the magic bytes and its
// first message, so the limit is long.
func (s *Server) handshakeReadLimit() time.Duration {
	if s.handshakeTimeout > 0 {
		return s.handshakeTimeout
	}
	return CLIENT_EXPIRED * time.Second
}

// handshakeWriteLimit is how long the write of the handshake reply can take.
// handshake holds clientLock during that write, so the limit is short.
func (s *Server) handshakeWriteLimit() time.Duration {
	if s.handshakeTimeout > 0 {
		return s.handshakeTimeout
	}
	return HEARTBEAT_RATE * time.Second
}

// Dial a client serial port. The server will maintain this connection until
// the VM is unregistered, the server is destroyed or a later DialSerial on the
// same path replaces this one. A VM that quit has no serial port, so the
// monitor keeps dialing until the VM starts again or a new QEMU replaces it.
func (s *Server) DialSerial(path, uuid string) error {
	s.connsLock.Lock()
	s.serialID++
	id := s.serialID
	s.serials[path] = id
	s.connsLock.Unlock()

	dial := func(path string) (net.Conn, error) {
		log.Info("dial serial: %v", path)

		s.connsLock.Lock()
		defer s.connsLock.Unlock()

		if s.serials[path] != id {
			return nil, errSerialReplaced
		}

		// Destroy closed the connections already. A new one would stay open.
		if s.destroyed() {
			return nil, errors.New("server is destroyed")
		}

		// close any lingering connections to this client
		if conn, ok := s.conns[path]; ok {
			conn.Close()
		}

		// connect!
		conn, err := net.Dial("unix", path)
		if err != nil {
			return nil, err
		}

		s.conns[path] = conn

		return conn, nil
	}

	// Monitor this client connection, reconnecting when the client handler
	// completes if the VM still exists.
	go func() {
		var failed bool

		// stop ends the monitor. A newer monitor for this path owns the
		// connection, so stop leaves it alone. Caller must hold connsLock.
		stop := func() {
			if s.serials[path] != id {
				return
			}
			if conn := s.conns[path]; conn != nil {
				conn.Close()
				delete(s.conns, path)
			}
			delete(s.serials, path)
		}

		for {
			// Check under connsLock, so stop and a new DialSerial for this
			// path do not interleave.
			s.connsLock.Lock()
			s.clientLock.Lock()
			_, exists := s.vms[uuid]
			s.clientLock.Unlock()

			if !exists || s.destroyed() {
				log.Debug("vm %s (serial://%s) no longer exists -- closing serial connection", uuid, path)
				stop()
				s.connsLock.Unlock()

				return
			}
			s.connsLock.Unlock()

			conn, err := dial(path)
			if errors.Is(err, errSerialReplaced) {
				log.Debug("serial port %v: %v", path, err)
				return
			} else if err != nil {
				// A VM that quit has no serial port until it starts again.
				// Log only the first error in a row as an error.
				if failed {
					log.Debug("dialing serial port %v failed: %v", path, err)
				} else {
					log.Error("dialing serial port %v failed: %v", path, err)
				}
				failed = true
				time.Sleep(s.redialInterval())

				continue
			}
			failed = false

			cli, err := s.handshake(conn, uuid)
			if err != nil {
				if errors.Is(err, errClientTooOld) {
					log.Error("%v", err.Error())

					s.connsLock.Lock()
					stop()
					s.connsLock.Unlock()

					return
				}

				log.Debug("handshake failed (due to %v) - retrying", err)
				time.Sleep(s.redialInterval())

				continue
			}

			// This blocks, but will return on a loss of connection to the client.
			s.clientHandler(cli)

			log.Debug("client handler for %s completed", path)
		}
	}()

	return nil
}

// CloseUnix closes a unix domain socket created via ListenUnix.
func (s *Server) CloseUnix(path string) error {
	log.Info("close UNIX: %v", path)

	s.listenersLock.Lock()
	defer s.listenersLock.Unlock()

	l, ok := s.listeners[path]
	if !ok {
		log.Info("tried to close unknown path: %v", path)
		return nil
	}

	if err := l.Close(); err != nil {
		return err
	}

	delete(s.listeners, path)
	return nil
}

// removeAll is a variable so that tests can replace it.
var removeAll = os.RemoveAll

// NewCommand posts a new command to the active command list. The command ID is
// returned. It deletes the responses to an older command with the same ID, such
// as one from before ClearCommands.
func (s *Server) NewCommand(c *Command) int {
	log.Debug("NewCommand: %v", c)

	// A guest can leave many files for the next ID. Delete them with no lock
	// first, so that the other commands and the clients do not wait.
	s.commandLock.Lock()
	next := s.commandCounter + 1
	s.commandLock.Unlock()
	removeAll(s.responsePath(&next))

	s.commandLock.Lock()
	defer s.commandLock.Unlock()

	s.commandCounter++
	c.ID = s.commandCounter
	s.commandSerial++
	c.Serial = s.commandSerial

	// before a client gets the command, so that no new response is deleted
	if err := removeAll(s.responsePath(&c.ID)); err != nil {
		log.Error("unable to delete the old responses to command %v: %v", c.ID, err)
	}

	s.commands[c.ID] = c

	go s.sendCommands("")
	return c.ID
}

// GetCommand returns copy of a command by ID or nil if it doesn't exist
func (s *Server) GetCommand(id int) *Command {
	s.commandLock.Lock()
	defer s.commandLock.Unlock()

	if v, ok := s.commands[id]; ok {
		return v.Copy()
	}

	return nil
}

// GetCommands returns a deep copy of the current command list
func (s *Server) GetCommands() map[int]*Command {
	s.commandLock.Lock()
	defer s.commandLock.Unlock()

	res := make(map[int]*Command)

	for k, v := range s.commands {
		res[k] = v.Copy()
	}

	return res
}

func (s *Server) GetProcesses(uuid string) ([]*Process, error) {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	var res []*Process

	c, ok := s.clients[uuid]
	if !ok {
		return nil, fmt.Errorf("no client with uuid: %v", uuid)
	}

	// ordered list of pids
	var pids []int
	for k, _ := range c.Processes {
		pids = append(pids, k)
	}
	sort.Ints(pids)

	for _, v := range pids {
		res = append(res, c.Processes[v])
	}
	return res, nil
}

func (s *Server) GetExitCode(id int, client string) (int, error) {
	var cid string

	s.clientLock.Lock()
	if _, ok := s.clients[client]; ok {
		cid = client
	} else {
		for _, c := range s.clients {
			if c.Hostname == client {
				cid = c.UUID
				break
			}
		}
	}
	s.clientLock.Unlock()

	if cid == "" {
		return 0, fmt.Errorf("%w %s", ErrUnknownClient, client)
	}

	path := filepath.Join(s.responsePath(&id), cid, "exitcode")

	if _, err := os.Stat(path); err != nil {
		return 0, err
	}

	body, err := ioutil.ReadFile(path)
	if err != nil {
		return 0, err
	}

	code, err := strconv.Atoi(strings.TrimSpace(string(body)))
	if err != nil {
		return 0, err
	}

	return code, nil
}

func (s *Server) GetResponse(id int, raw bool) (string, error) {
	base := filepath.Join(s.responsePath(&id))
	res, err := s.getResponses(base, raw)

	if os.IsNotExist(err) {
		return res, fmt.Errorf("%w for %v", ErrNoResponses, id)
	}

	return res, err
}

func (s *Server) GetResponses(raw bool) (string, error) {
	res, err := s.getResponses(s.responsePath(nil), raw)

	if os.IsNotExist(err) {
		// if the responses directory doesn't exist, don't report an error,
		// just return an empty result
		return res, nil
	}

	return res, err
}

// GetClientResponses returns the stdout and stderr recorded for each client
// that responded to command id, or to every command if id is nil. Results are
// sorted by command ID then client UUID.
func (s *Server) GetClientResponses(id *int) ([]ClientResponse, error) {
	res := []ClientResponse{}

	var ids []int
	if id != nil {
		ids = append(ids, *id)
	} else {
		entries, err := os.ReadDir(s.responsePath(nil))
		if os.IsNotExist(err) {
			return res, nil
		} else if err != nil {
			return nil, err
		}

		for _, e := range entries {
			if v, err := strconv.Atoi(e.Name()); err == nil && e.IsDir() {
				ids = append(ids, v)
			}
		}
	}

	for _, v := range ids {
		base := s.responsePath(&v)

		entries, err := os.ReadDir(base)
		if os.IsNotExist(err) && id != nil {
			return nil, fmt.Errorf("%w for %v", ErrNoResponses, v)
		} else if err != nil {
			return nil, err
		}

		for _, e := range entries {
			if !e.IsDir() {
				continue
			}

			r := ClientResponse{ID: v, UUID: e.Name()}

			for name, dst := range map[string]*string{"stdout": &r.Stdout, "stderr": &r.Stderr} {
				path := filepath.Join(base, e.Name(), name)

				// a received file may have created a directory with this name
				if fi, err := os.Stat(path); os.IsNotExist(err) || (err == nil && !fi.Mode().IsRegular()) {
					continue
				}

				data, err := os.ReadFile(path)
				if err != nil {
					return nil, err
				}
				*dst = string(data)
			}

			res = append(res, r)
		}
	}

	sort.Slice(res, func(i, j int) bool {
		if res[i].ID != res[j].ID {
			return res[i].ID < res[j].ID
		}
		return res[i].UUID < res[j].UUID
	})

	return res, nil
}

// GetClientInfo returns a serializable summary of every active client, sorted
// by UUID.
func (s *Server) GetClientInfo() []ClientInfo {
	res := []ClientInfo{}

	for _, c := range s.GetClients() {
		res = append(res, ClientInfo{
			UUID:     c.UUID,
			Hostname: c.Hostname,
			Arch:     c.Arch,
			OS:       c.OS,
			Version:  c.Version,
			IPs:      c.IPs,
			MACs:     c.MACs,
		})
	}

	sort.Slice(res, func(i, j int) bool { return res[i].UUID < res[j].UUID })

	return res
}

// GetClients returns a list of every active client
func (s *Server) GetClients() map[string]*Client {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	res := make(map[string]*Client)

	// deep copy
	for u, c := range s.clients {
		res[u] = &Client{
			UUID:          c.UUID,
			Arch:          c.Arch,
			OS:            c.OS,
			Version:       c.Version,
			Hostname:      c.Hostname,
			SHA256:        c.SHA256,
			LastCommandID: c.LastCommandID,
			Processes:     make(map[int]*Process),
		}
		res[u].Capabilities = append(res[u].Capabilities, c.Capabilities...)
		for _, ip := range c.IPs {
			res[u].IPs = append(res[u].IPs, ip)
		}
		for _, mac := range c.MACs {
			res[u].MACs = append(res[u].MACs, mac)
		}
		for k, v := range c.Processes {
			res[u].Processes[k] = v
		}
	}

	return res
}

// HasClient checks whether a client exists with the given identifier.
func (s *Server) HasClient(c string) bool {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	_, ok := s.clients[c]
	return ok
}

// Clients returns the number of clients connected to the server.
func (s *Server) Clients() int {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	return len(s.clients)
}

// DeleteCommand removes a command from the active command list. Any in-flight
// messages held by any clients may still return a response to the deleted
// command.
func (s *Server) DeleteCommand(id int) error {
	log.Debug("delete command: %v", id)

	s.commandLock.Lock()
	defer s.commandLock.Unlock()

	if _, ok := s.commands[id]; ok {
		delete(s.commands, id)
		return nil
	} else {
		return fmt.Errorf("command %v not found", id)
	}
}

// DeleteCommands removes all commands with the specified prefix.
func (s *Server) DeleteCommands(prefix string) error {
	log.Debug("delete commands: `%v`", prefix)

	s.commandLock.Lock()
	defer s.commandLock.Unlock()

	var matched bool

	for id, c := range s.commands {
		if c.Prefix == prefix {
			matched = true
			delete(s.commands, id)
		}
	}

	if !matched {
		return fmt.Errorf("no such prefix: `%v`", prefix)
	}

	return nil
}

// ClearCommands deletes all commands and sets the command ID counter back to
// zero. As with DeleteCommand, any in-flight responses may still be returned.
func (s *Server) ClearCommands() {
	log.Debug("clearing commands")

	s.commandLock.Lock()
	defer s.commandLock.Unlock()

	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	s.commandCounter = 0
	s.commands = make(map[int]*Command)

	for _, c := range s.clients {
		c.maxCommandID = 0
	}
}

// DeleteResponse removes all responses for the given ID. Any in-flight
// responses will not be deleted.
func (s *Server) DeleteResponse(id int) error {
	log.Debug("delete response: %v", id)

	// grab the client lock so that no more responses can be processed until
	// we're finished.
	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	path := filepath.Join(s.responsePath(&id))

	return os.RemoveAll(path)
}

// DeleteResponses removes all commands with the specified prefix.
func (s *Server) DeleteResponses(prefix string) error {
	log.Debug("delete responses: `%v`", prefix)

	s.commandLock.Lock()
	defer s.commandLock.Unlock()

	// grab the client lock so that no more responses can be processed until
	// we're finished.
	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	var matched bool

	for id, c := range s.commands {
		if c.Prefix == prefix {
			if err := os.RemoveAll(s.responsePath(&id)); err != nil {
				return err
			}

			matched = true
		}
	}

	if !matched {
		return fmt.Errorf("no such prefix: `%v`", prefix)
	}

	return nil
}

// ClearResponses deletes all responses received so far. It may not affect
// responses that are still in-flight.
func (s *Server) ClearResponses() error {
	log.Debug("clearing responses")

	// grab the client lock so that no more responses can be processed until
	// we're finished.
	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	log.Debug("cleared responses")

	return os.RemoveAll(s.responsePath(nil))
}

func (s *Server) RegisterVM(vm VM) {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	s.vms[vm.GetUUID()] = vm
}

// UnregisterVM removes the VM and clears its cc_active state.
func (s *Server) UnregisterVM(vm VM) {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	delete(s.vms, vm.GetUUID())
	vm.SetCCActive(false)
}

// setCCActive sets cc_active on the VM registered for uuid, if there is one.
// uuid is the key in s.clients, which handshake set to the s.vms key. Caller
// must hold clientLock.
func (s *Server) setCCActive(uuid string, active bool) {
	if vm, ok := s.vms[uuid]; ok {
		vm.SetCCActive(active)
	}
}

func (s *Server) destroyed() bool {
	return atomic.LoadUint64(&s.isdestroyed) > 0
}

// responsePath returns the directory for responses. If an ID is specified, it
// is added to the path.
func (s *Server) responsePath(id *int) string {
	if id == nil {
		return filepath.Join(s.path, s.subpath, RESPONSE_PATH)
	}

	return filepath.Join(s.path, s.subpath, RESPONSE_PATH, strconv.Itoa(*id))
}

// makeResponseDir creates the response folder and its parents if they do not
// exist.
func (s *Server) makeResponseDir() error {
	return os.MkdirAll(s.responsePath(nil), 0775)
}

// recvFile writes part of a file that a client sent to the response folder.
// tmps holds the temporary file of each transfer that is in progress.
func (s *Server) recvFile(uuid string, f *File, tmps map[string]string) error {
	if err := s.makeResponseDir(); err != nil {
		return err
	}

	// the name and uuid come from the guest, keep them inside the response dir
	if !filepath.IsLocal(f.Name) || !filepath.IsLocal(uuid) || filepath.Clean(f.Name) == "." {
		return fmt.Errorf("invalid file name from client %q: %q", uuid, f.Name)
	}

	fpath := filepath.Join(s.responsePath(&f.ID), uuid, f.Name)
	f.Perm &= os.ModePerm // the guest sets the mode, do not let it make a setuid file
	tmp := tmps[fpath]
	err := f.Recv(fpath, &tmp)
	if tmp == "" {
		delete(tmps, fpath)
	} else {
		tmps[fpath] = tmp
	}

	return err
}

// nextAcceptDelay returns the wait after one more failed Accept: 5 ms at first,
// and then two times the last wait, up to 1 s.
func nextAcceptDelay(delay time.Duration) time.Duration {
	return min(max(2*delay, 5*time.Millisecond), time.Second)
}

// serve accepts connections on ln until ln is closed. It retries a failed Accept
// with backoff. uuid is the UUID of the VM that owns ln, or "" for any VM.
func (s *Server) serve(addr, uuid string, ln net.Listener) {
	defer func() {
		s.listenersLock.Lock()
		defer s.listenersLock.Unlock()

		if s.listeners[addr] == ln {
			delete(s.listeners, addr)
		}
		log.Info("closed listener: %v", addr)
	}()

	var delay time.Duration

	for {
		conn, err := ln.Accept()
		if err != nil {
			// the server is being destroyed or CloseUnix was called
			if errors.Is(err, net.ErrClosed) {
				return
			}

			// the error can be temporary, for example too many open files
			delay = nextAcceptDelay(delay)
			log.Error("serving %v: %v", addr, err)
			time.Sleep(delay)
			continue
		}
		delay = 0

		remote := conn.RemoteAddr()

		log.Debug("client connected: %v -> %v", remote, addr)

		// handshake reads from the client, so run it apart from the accept
		// loop and do not let a silent client hold it for ever.
		go func() {
			conn.SetReadDeadline(time.Now().Add(s.handshakeReadLimit()))
			c, err := s.handshake(conn, uuid)
			if err != nil {
				if err != io.EOF {
					// suppress these, VM was probably never started
					log.Error("handshake failed: %v", err)
				}
				conn.Close()
				return
			}
			conn.SetReadDeadline(time.Time{})

			s.clientHandler(c)
			log.Debug("client disconnected: %v -> %v", remote, addr)
		}()
	}
}

// handshake performs a handshake with the client, returning the new client if
// there were no errors.
func (s *Server) handshake(conn net.Conn, expectedUUID string) (*client, error) {
	// read until we see the magic bytes
	var buf [3]byte
	for string(buf[:]) != "RON" {
		// shift the buffer
		buf[0] = buf[1]
		buf[1] = buf[2]
		// read the next byte
		_, err := conn.Read(buf[2:])
		if err != nil {
			return nil, err
		}
	}

	// write magic bytes back
	if _, err := io.WriteString(conn, "RON"); err != nil {
		return nil, err
	}

	c := &client{
		conn:            conn,
		enc:             gob.NewEncoder(conn),
		dec:             gob.NewDecoder(conn),
		pipeReaders:     make(map[string]*miniplumber.Reader),
		pipeWriters:     make(map[string]chan<- string),
		cancelHeartbeat: make(chan struct{}),
	}

	// get the first client struct as a handshake
	var m Message
	if err := c.dec.Decode(&m); err != nil {
		return nil, err
	}

	// A serial port or the cc socket of a container belongs to one specific VM,
	// so its expected UUID is host-controlled. Guests without DMI can leave
	// their UUID empty and adopt this trusted identity from the handshake
	// response. Unbound clients must provide an identity of their own.
	if err := bindClientUUID(&m, expectedUUID); err != nil {
		return nil, err
	}

	// the UUID is the name of the folder for the responses of the client
	if u := m.Client.UUID; u == "." || u == ".." || strings.ContainsRune(u, filepath.Separator) {
		return nil, fmt.Errorf("invalid client UUID %q", u)
	}

	update := s.updateFileFor(m.Client)

	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	// Destroy waits for the clients to go. A handshake that ends after
	// Destroy started must not add a client.
	if s.destroyed() {
		return nil, errors.New("server is destroyed")
	}

	// a bound connection keeps the UUID of its VM, also when the mangled
	// UUID that the guest reports is the UUID of another VM
	uuid := m.Client.UUID
	if expectedUUID != "" {
		uuid = expectedUUID
	}

	var namespace string

	if s.UseVMs {
		vm, ok := s.vms[uuid]
		if !ok && expectedUUID == "" {
			// try again after unmangling the uuid, which qemu does in certain
			// versions
			uuid = unmangle(uuid)
			vm, ok = s.vms[uuid]
		}
		if !ok {
			return nil, fmt.Errorf("unregistered client %v", m.Client.UUID)
		}

		namespace = vm.GetNamespace()
	}

	if _, ok := s.clients[uuid]; ok {
		return nil, fmt.Errorf("client %v already exists!", uuid)
	}

	c.Namespace = namespace
	c.mangled = uuid != m.Client.UUID

	if m.Client.Version != version.Revision {
		log.Warn("mismatched miniccc version on %v: %v", m.Client.Hostname, m.Client.Version)
	}

	if majorVersion(m.Version) > 0 {
		log.Debug("starting heartbeat to client %s", m.Client.UUID)

		// Only send heartbeats to client if message version is present to prevent
		// older clients from failing against this version of the server (sending a
		// message to a client that doesn't recognize the message type will cause
		// the client to fail).
		// copy the UUID: the handshake unmangles m.Client.UUID after this
		hbUUID := m.Client.UUID
		go func() {
			t := time.NewTicker(s.heartbeatInterval())

			for {
				select {
				case <-c.cancelHeartbeat:
					log.Debug("stopping heartbeats to client %s", hbUUID)
					t.Stop()
					return
				case <-t.C:
					log.Debug("sending HEARTBEAT to client %s", hbUUID)
					m := Message{Type: MESSAGE_HEARTBEAT, Version: "v1"}
					c.sendMessage(&m) // a loss of connection is detected elsewhere.
				}
			}
		}()
	} else {
		return nil, fmt.Errorf("client %s: %w", m.Client.UUID, errClientTooOld)
	}

	// limit the write, so a client that does not read cannot hold clientLock
	if err := c.sendMessageWithin(&m, s.handshakeWriteLimit()); err != nil {
		// client disconnected before it read the full handshake
		close(c.cancelHeartbeat)
		if err != io.EOF {
			log.Errorln(err)
		}
		return nil, err
	}

	c.Client = m.Client
	c.UUID = uuid
	c.uuid = uuid
	log.Debug("new client: %v", m.Client)

	c.checkin = time.Now()

	s.clients[c.UUID] = c
	s.setCCActive(c.UUID, true)

	if update != "" {
		s.startUpdate(c, update)
	}

	return c, nil
}

func bindClientUUID(m *Message, expectedUUID string) error {
	if m.Client == nil {
		return fmt.Errorf("client handshake missing client metadata")
	}
	if m.Client.UUID != "" {
		// qemu can mangle the UUID that the guest reports
		if expectedUUID != "" && m.Client.UUID != expectedUUID && unmangle(m.Client.UUID) != expectedUUID {
			return fmt.Errorf("client UUID %v does not match VM %v", m.Client.UUID, expectedUUID)
		}

		return nil
	}
	if expectedUUID == "" {
		return fmt.Errorf("client handshake missing UUID without VM binding")
	}

	m.Client.UUID = expectedUUID
	m.UUID = expectedUUID
	log.Info("bound client to VM UUID %s", expectedUUID)
	return nil
}

// client and transport handler for connections.
func (s *Server) clientHandler(c *client) {
	defer c.conn.Close()
	defer s.removeClient(c)

	// Set up minitunnel, dialing the server that should be running on the
	// client's side. Data is Trunk'd via Messages.
	local, remote := net.Pipe()
	defer local.Close()
	defer remote.Close()

	go func() {
		Trunk(remote, c.uuid, c.sendMessage)
		// nobody reads remote now, so end the writes to both ends
		remote.Close()
	}()

	go func() {
		tunnel, err := minitunnel.Dial(local)
		if err != nil {
			log.Error("dial: %v", err)
			// nobody reads local now, so end a write to remote
			local.Close()
			return
		}

		s.clientLock.Lock()
		defer s.clientLock.Unlock()

		log.Debug("minitunnel created for %v", c.uuid)
		c.tunnel = tunnel
	}()

	// send the commands to our new client
	go s.sendCommands(c.uuid)

	// A transfer that the client does not finish leaves its temporary file.
	tmps := make(map[string]string)
	defer func() {
		for _, tmp := range tmps {
			os.Remove(tmp)
		}
	}()

	// warn once for each connection: the guest sets how often this occurs
	var warnedNoPlumber bool

	var err error

	for err == nil {
		if s.destroyed() {
			return
		}

		var m Message
		if err = c.dec.Decode(&m); err == nil {
			log.Debug("new message: %v", m.Type)

			// unmangle the client uuid if necessary
			if c.mangled {
				m.UUID = unmangle(m.UUID)
			}

			switch m.Type {
			case MESSAGE_TUNNEL:
				_, err = remote.Write(m.Tunnel)
			case MESSAGE_FILE:
				if m.Error != "" {
					log.Error("file error from %v: %v", c.uuid, m.Error)
					continue
				}
				if m.File == nil {
					err = fmt.Errorf("file message from %v without a file", c.uuid)
					break
				}
				if m.File.Data == nil && m.File.Offset == 0 && !m.File.EOF {
					// client requested file
					err = s.sendFile(c, m.File)
				} else {
					// client sent file
					err = s.recvFile(c.uuid, m.File, tmps)
				}
			case MESSAGE_CLIENT:
				if m.Client == nil {
					err = fmt.Errorf("client message from %v without a client", c.uuid)
					break
				}
				// the handshake set the UUID of this connection, so do not
				// let the client report for another UUID
				m.Client.UUID = c.uuid
				s.queueResponse(m.Client)
			case MESSAGE_COMMAND:
				// this shouldn't be sent via the client...
			case MESSAGE_PIPE:
				if s.plumber == nil {
					if !warnedNoPlumber {
						warnedNoPlumber = true
						log.Warn("dropping pipe messages from %v: this server has no plumber, so pipes do not work (for example with rond)", c.uuid)
					} else {
						log.Debug("dropping pipe message for %v: no plumber", c.uuid)
					}
					continue
				}
				c.pipeHandler(s.plumber, &m)
			case MESSAGE_UFS:
				c.ufsMessage(&m)
			default:
				err = fmt.Errorf("unknown message type: %v", m.Type)
			}
		}
	}

	// This is an OK error - likely just means the TCP connection was closed.
	if err == io.EOF {
		return
	}

	// This is an OK error - likely just means the client closed the connection.
	if strings.Contains(err.Error(), "connection reset by peer") {
		log.Debugln(err)
		return
	}

	// This is an OK error - likely just means the unix socket was closed.
	if strings.Contains(err.Error(), "use of closed network connection") {
		log.Debugln(err)
		return
	}

	log.Errorln(err)
}

// removeClient removes c from the client list, if it is still the registered
// client for its UUID, closing connections if possible. It does nothing if the
// client list has a different client for the same UUID, for example after the
// client reconnected.
func (s *Server) removeClient(c *client) {
	s.clientLock.Lock()

	// updateClient replaces c.Client while it holds clientLock
	uuid := c.UUID
	log.Debug("removeClient: %v", uuid)

	if s.clients[uuid] == c {
		s.dropClient(c)
		s.setCCActive(uuid, false)
	}
	s.clientLock.Unlock()

	// c's handler is exiting, so its plumbing goes whether or not it was
	// still registered
	c.closePipes()
}

// dropClient closes the client's connection and heartbeat and removes it from
// the client list. The caller must hold clientLock, and must call
// c.closePipes after releasing it: closing cancelHeartbeat releases a pipe
// write blocked in pipeHandler, which holds pipeLock until then.
func (s *Server) dropClient(c *client) {
	c.conn.Close()

	// stop Goroutine sending heartbeats to this client
	close(c.cancelHeartbeat)

	delete(s.clients, c.UUID)
}

// sendCommands send a commands message to the specified UUID. If UUID is not
// specified, the message is sent to all active clients.
func (s *Server) sendCommands(uuid string) {
	s.routeLock.Lock()
	defer s.routeLock.Unlock()

	s.commandLock.Lock()

	m := &Message{
		Type:     MESSAGE_COMMAND,
		Commands: make(map[int]*Command),
		UUID:     uuid,
	}

	for k, v := range s.commands {
		m.Commands[k] = v.Copy()
	}

	write := s.route(m)

	// do not hold commandLock during the network writes
	s.commandLock.Unlock()
	write()
}

// NewFilesSendCommand creates a command to send to clients to read the listed
// files, expanding globs.
func (s *Server) NewFilesSendCommand(files []string) (*Command, error) {
	cmd := &Command{}

	for _, f := range files {
		f = filepath.Clean(f)

		if filepath.IsAbs(f) && !isSubdir(s.path, f) {
			return nil, fmt.Errorf("can only send files from %v", s.path)
		}

		var send []string
		var err error

		if filepath.IsAbs(f) {
			// if the file is absolute, glob it
			send, err = filepath.Glob(f)
		} else {
			// if the file is relative, look in the subpath first and then in
			// the global directory
			dir := filepath.Join(s.path, s.subpath)

			send, err = filepath.Glob(filepath.Join(dir, f))
			if err != nil || len(send) == 0 {
				dir = s.path
				send, err = filepath.Glob(filepath.Join(dir, f))
			}

			// make all files relative, won't do anything if there was an error
			for i, v := range send {
				if rel, err := filepath.Rel(s.path, v); err != nil || !filepath.IsLocal(rel) {
					return nil, fmt.Errorf("can only send files from %v", s.path)
				}

				v2, err := filepath.Rel(dir, v)
				if err != nil {
					return nil, err
				}

				log.Info("send %v, rel: %v", v, v2)

				send[i] = v2
			}
		}

		if err != nil || len(send) == 0 {
			return nil, fmt.Errorf("no such file: %v", f)
		}

		cmd.FilesSend = append(cmd.FilesSend, send...)
	}

	return cmd, nil
}

// sendFile reads the requested file and sends it in multiple chunks to the
// client. If the request has the size and hash of the client copy and the
// server file matches, it sends one Unchanged message instead.
func (s *Server) sendFile(c *client, req *File) error {
	filename := req.Name
	log.Debug("sendFile: %v to %v", filename, c.uuid)

	send := func(dir, fpath string) error {
		if req.Hash != "" && sameFile(fpath, req.Size, req.Hash) {
			rel, err := filepath.Rel(dir, fpath)
			if err != nil {
				return err
			}
			return c.sendMessage(&Message{
				Type: MESSAGE_FILE,
				File: &File{Name: rel, Unchanged: true, EOF: true},
			})
		}
		return SendFile(dir, fpath, 0, PART_SIZE, c.sendMessage)
	}

	// the name comes from the guest, keep it inside the files dir, links
	// included. Names can leave the subpath: NewFilesSendCommand sends
	// "../shared" for a file in the files dir.
	root, err := filepath.EvalSymlinks(s.path)
	if err != nil {
		return fmt.Errorf("invalid file request from client %q: %q", c.uuid, filename)
	}
	inFiles := func(p string) bool { return inFilesDir(s.path, root, p) }

	// try to send version from subpath first
	dir := filepath.Join(s.path, s.subpath)
	fpath := filepath.Join(dir, filename)
	if _, err := os.Stat(fpath); err == nil && inFiles(fpath) {
		// found file in subpath
		return send(dir, fpath)
	}

	dir = s.path
	fpath = filepath.Join(dir, filename)
	if !inFiles(fpath) {
		return fmt.Errorf("invalid file request from client %q: %q", c.uuid, filename)
	}
	return send(dir, fpath)
}

// sameFile reports whether the regular file at fpath has the given size and
// sha256 hash (hex). It hashes the file only when the size matches.
func sameFile(fpath string, size int64, hash string) bool {
	f, err := os.Open(fpath)
	if err != nil {
		return false
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != size {
		return false
	}

	// a failed read gives a partial hash, which does not match
	h := sha256.New()
	io.Copy(h, f)

	return hex.EncodeToString(h.Sum(nil)) == hash
}

// inFilesDir reports whether p, a path under dir, stays inside dir once its
// links are resolved. root is dir with its own links resolved. A missing path
// with no links in it passes: it has no target to escape through, and SendFile
// reports it. A path through a link that does not resolve fails: the link's
// target could appear before SendFile opens it.
func inFilesDir(dir, root, p string) bool {
	local := func(base, p string) bool {
		rel, err := filepath.Rel(base, p)
		return err == nil && filepath.IsLocal(rel)
	}

	if !local(dir, p) {
		return false
	}

	real, err := filepath.EvalSymlinks(p)
	if err == nil {
		return local(root, real)
	}

	// EvalSymlinks fails on a dangling link anywhere in p, so check every
	// component that exists, not just the last one
	dir = filepath.Clean(dir)
	for q := p; q != dir && local(dir, q); q = filepath.Dir(q) {
		if fi, err := os.Lstat(q); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

// route an outgoing message to one or all clients, according to UUID. route
// picks the clients and their messages while it holds clientLock. It returns a
// function that writes them. The caller must hold commandLock when it calls
// route. It calls the returned function after it releases commandLock and
// clientLock, so a client that does not read cannot block their other users.
// The caller must hold routeLock until the function returns, which keeps the
// messages to one client in order.
func (s *Server) route(m *Message) func() {
	var maxCommandID int
	for i := range m.Commands {
		if i > maxCommandID {
			maxCommandID = i
		}
	}

	type outgoing struct {
		uuid string
		c    *client
		m    *Message
	}

	// prepare returns the message to send to the client, or nil if there is
	// nothing to send. The caller must hold clientLock.
	prepare := func(uuid string) *outgoing {
		// create locally scoped pointer to message
		m := m

		c, ok := s.clients[uuid]
		if !ok {
			log.Error("no such client %v", uuid)
			return nil
		}

		if c.maxCommandID == maxCommandID {
			log.Debug("no commands for %v", uuid)
			return nil
		}

		if m.Type == MESSAGE_COMMAND {
			if _, ok := s.vms[uuid]; s.UseVMs && !ok {
				// odd, someone must have unregistered the client...
				log.Error("unregistered client %v", uuid)
				return nil
			}

			// create a copy of the Message
			m2 := *m
			m2.Commands = map[int]*Command{}

			// filter the commands to relevant ones
			for i, cmd := range m.Commands {
				if i <= c.maxCommandID {
					continue
				}
				if s.UseVMs {
					s.loadVMTags(uuid, c, cmd.Filter)
				}
				if c.Matches(cmd.Filter) && !(cmd.Once && s.commands[i].sentTo[uuid]) {
					m2.Commands[i] = cmd
				}
			}

			if len(m2.Commands) == 0 {
				c.maxCommandID = maxCommandID
				log.Debug("no commands for %v", uuid)
				return nil
			}

			// keep maxCommandID so that the commands are sent after the update
			if c.updating {
				log.Info("holding %v commands for %v during its update", len(m2.Commands), uuid)
				return nil
			}

			c.maxCommandID = maxCommandID

			m = &m2
		}

		return &outgoing{uuid, c, m}
	}

	send := func(o *outgoing) {
		if err := o.c.sendMessage(o.m); err != nil {
			if strings.Contains(err.Error(), "broken pipe") {
				log.Debug("client disconnected: %v", o.uuid)
			} else {
				log.Info("unable to send message to %v: %v", o.uuid, err)
			}
		} else if o.m.Type == MESSAGE_COMMAND {
			s.commandLock.Lock()
			defer s.commandLock.Unlock()
			for id, sent := range o.m.Commands {
				// During the write, the command can be deleted, and a new
				// command can get its ID. Serial tells them apart.
				if cmd, ok := s.commands[id]; ok && cmd.Serial == sent.Serial {
					cmd.Issued++
					if cmd.Once {
						if cmd.sentTo == nil {
							cmd.sentTo = make(map[string]bool)
						}
						cmd.sentTo[o.uuid] = true
					}
				}
			}
		}
	}

	var out []*outgoing

	s.clientLock.Lock()
	if m.UUID != "" {
		if o := prepare(m.UUID); o != nil {
			out = append(out, o)
		}
	} else {
		for uuid := range s.clients {
			if o := prepare(uuid); o != nil {
				out = append(out, o)
			}
		}
	}
	s.clientLock.Unlock()

	// send to all clients in parallel
	return func() {
		var wg sync.WaitGroup
		for _, o := range out {
			wg.Add(1)

			go func(o *outgoing) {
				defer wg.Done()

				send(o)
			}(o)
		}

		wg.Wait()
	}
}

// loadVMTags sets c.Tags from the tags of the VM registered for uuid, then
// overrides each key in the Tags of f with the non-empty VM info field of the
// same name, so that c.Matches can match f. It keeps the tag for a key in the
// HasTags of f. The result is only for f: another filter can need the info field
// of that key. It returns false when no VM is registered for uuid. The caller
// must hold clientLock.
func (s *Server) loadVMTags(uuid string, c *client, f *Filter) bool {
	vm, ok := s.vms[uuid]
	if !ok {
		return false
	}

	c.Tags = vm.GetTags()

	if f == nil {
		return true
	}

	for k := range f.Tags {
		if f.HasTags[k] {
			continue
		}

		if v, _ := vm.Info(k); v != "" {
			c.Tags[k] = v
		}
	}

	return true
}

// queueResponse queues c for responseHandler. It drops c after Destroy closed
// the queue.
func (s *Server) queueResponse(c *Client) {
	s.responsesLock.RLock()
	defer s.responsesLock.RUnlock()

	if s.responsesClosed {
		log.Debug("dropping response of %v: server is destroyed", c.UUID)
		return
	}

	s.responses <- c
}

// process responses, writing files when necessary
func (s *Server) responseHandler() {
	defer close(s.handlerDone)

	for cin := range s.responses {
		log.Debug("responseHandler: %v", cin.UUID)

		// update all the client fields
		s.updateClient(cin)

		// ingest responses from this client
		for _, v := range cin.Responses {
			log.Debug("got response %v : %v", cin.UUID, v.ID)
			s.writeResponse(cin.UUID, v)
			// count the response only once its files can be read, since cc
			// users poll the count and then read the files
			s.commandCheckIn(v.ID, cin.UUID)
		}
	}
}

// writeResponse records a client's response to a command in the response
// folder. Errors are logged: the client did respond, so it is still counted.
func (s *Server) writeResponse(uuid string, v *Response) {
	path := filepath.Join(s.responsePath(&v.ID), uuid)

	if err := s.makeResponseDir(); err != nil {
		log.Error("could not record response %v for %v: %v", v.ID, uuid, err)
		return
	}

	if err := os.MkdirAll(path, os.FileMode(0770)); err != nil {
		log.Error("could not record response %v for %v: %v", v.ID, uuid, err)
		return
	}

	// generate exitcode file
	if v.RecordExitCode {
		err := ioutil.WriteFile(filepath.Join(path, "exitcode"), []byte(strconv.Itoa(v.ExitCode)), os.FileMode(0660))
		if err != nil {
			log.Error("could not record exit code %v for %v: %v", v.ID, uuid, err)
		}
	}

	// generate stdout and stderr if they exist
	if v.Stdout != "" {
		err := ioutil.WriteFile(filepath.Join(path, "stdout"), []byte(v.Stdout), os.FileMode(0660))
		if err != nil {
			log.Error("could not record stdout %v for %v: %v", v.ID, uuid, err)
		}
	}

	if v.Stderr != "" {
		err := ioutil.WriteFile(filepath.Join(path, "stderr"), []byte(v.Stderr), os.FileMode(0660))
		if err != nil {
			log.Error("could not record stderr %v for %v: %v", v.ID, uuid, err)
		}
	}
}

// updateClient updates the client fields and pushes the VM tags state
func (s *Server) updateClient(cin *Client) {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	c, ok := s.clients[cin.UUID]
	if !ok {
		// the client probably disconnected between sending the heartbeat and
		// us processing it. We'll still process any command responses but
		// shouldn't try to update the client itself.
		log.Debug("unknown client %v", cin.UUID)
		return
	}

	c.Client = cin
	c.checkin = time.Now()

	if !s.UseVMs {
		return
	}

	vm, ok := s.vms[cin.UUID]
	if !ok {
		// see above but for the VM.
		log.Debug("unregistered client %v", cin.UUID)
		return
	}

	for k, v := range cin.Tags {
		vm.SetTag(k, v)
	}
}

// mark which commands have been responded to by which client
func (s *Server) commandCheckIn(id int, uuid string) {
	log.Debug("commandCheckIn %v %v", id, uuid)

	s.commandLock.Lock()
	defer s.commandLock.Unlock()

	if c, ok := s.commands[id]; ok {
		c.CheckedIn = append(c.CheckedIn, uuid)
	} else {
		log.Error("command checkin: command %v does not exist", id)
	}
}

// clientReaper periodically flushes old entries from the client list
func (s *Server) clientReaper() {
	ticker := time.NewTicker(s.reaperRate)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopReaper:
			log.Debug("reaping client reaper")
			return
		case <-ticker.C:
		}

		// close the pipes outside clientLock, see dropClient
		for _, v := range s.reapClients() {
			v.closePipes()
		}
	}
}

// reapClients removes the clients that did not check in within clientExpiry
// and returns them; the caller must call closePipes on each after reapClients
// returns. It sets cc_active to false for the VMs of these clients and to true
// for the VMs of all other clients.
func (s *Server) reapClients() []*client {
	s.clientLock.Lock()
	defer s.clientLock.Unlock()

	var expired []*client
	for k, v := range s.clients {
		// checked in more recently than expiration time
		active := time.Now().Sub(v.checkin) < s.clientExpiry

		if !active {
			log.Debug("client %v expired", k)
			s.dropClient(v)
			expired = append(expired, v)
		}

		s.setCCActive(k, active)
	}

	return expired
}

func (s *Server) getResponses(base string, raw bool) (string, error) {
	var res string
	walker := func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if !info.IsDir() {
			relPath, err := filepath.Rel(s.responsePath(nil), path)
			if err != nil {
				return err
			}

			// Hide the file of writeResponse, and not a received file. A received
			// /exitcode has the same path, so it stays hidden.
			if ok, _ := filepath.Match("*/*/exitcode", relPath); ok {
				return nil
			}

			log.Debug("add to response files: %v", path)

			data, err := ioutil.ReadFile(path)
			if err != nil {
				return err
			}

			if !raw {
				res += fmt.Sprintf("%v:\n", relPath)
			}

			res += fmt.Sprintf("%v\n", string(data))
		}

		return nil
	}

	err := filepath.Walk(base, walker)
	return res, err
}
