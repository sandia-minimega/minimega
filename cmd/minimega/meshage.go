// Copyright (2013) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"encoding/gob"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/iomeshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/miniplumber"
	"github.com/sandia-minimega/minimega/v2/internal/nscapture"
	"github.com/sandia-minimega/minimega/v2/internal/version"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"github.com/sandia-minimega/minimega/v2/pkg/ranges"
)

type meshageCommand struct {
	minicli.Command       // embed a minicli command
	TID             int32 // unique ID for command/response pair
}

type meshageResponse struct {
	minicli.Response       // embed a minicli response
	TID              int32 // unique ID for command/response pair
}

// meshageVMLaunch is sent by the scheduler to launch VMs on a remote host
type meshageVMLaunch struct {
	*QueuedVMs // embed

	Namespace string
	TID       int32  // unique ID for command/response pair
	From      string // node scheduling the launch
}

// meshageVMResponse is sent back to the scheduler to notify it of any errors
// that occurred
type meshageVMResponse struct {
	Errors []string // Errors from launch, can't actually encode error type
	TID    int32    // unique ID for command/response pair
}

// meshNode has the methods of meshage.Node that minimega uses after the start.
type meshNode interface {
	Name() string
	Mesh() map[string][]string
	BroadcastRecipients() []string
	Broadcast(body interface{}) ([]string, error)
	Set(recipients []string, body interface{}) ([]string, error)
	Dial(addr string) error
	Hangup(host string) error
	GetDegree() uint
	SetDegree(degree uint)
	Dot() string
}

var (
	meshageNode meshNode

	meshageCommandChan  = make(chan *meshage.Message, 1024)
	meshageResponseChan = make(chan *meshage.Message, 1024)
	meshageVMLaunchChan = make(chan *meshage.Message, 1024)

	meshageTimeout atomic.Int64 // a time.Duration, 0 is no timeout

	// meshageVMWaiters has the channel of each launch that waits, by TID
	meshageVMWaiters     = map[int32]chan meshageVMResponse{}
	meshageVMWaitersLock sync.Mutex
)

func init() {
	gob.Register(meshageCommand{})
	gob.Register(meshageResponse{})
	gob.Register(meshageVMLaunch{})
	gob.Register(meshageVMResponse{})
	gob.Register(iomeshage.Message{})
	gob.Register(miniplumber.Message{})
	gob.Register(meshageLogMessage{})
	gob.Register(meshageStatusMessage{})
	gob.Register(nscapture.Batch{})
	gob.Register(nscapture.Control{})
}

func meshageStart(host, namespace string, degree, msaTimeout uint, broadcastIP string, port int) error {
	// 0 seconds makes the mesh loops spin. internal/meshage doubles the timeout
	// for its deadlines, so twice maxMSATimeout must fit in a time.Duration.
	const maxMSATimeout = uint64(math.MaxInt64 / int64(2*time.Second))

	if msaTimeout == 0 {
		return errors.New("invalid MSA timeout 0 for meshage: -msa must be at least 1")
	}
	if uint64(msaTimeout) > maxMSATimeout {
		return fmt.Errorf("invalid MSA timeout %d for meshage: -msa must be at most %d", msaTimeout, maxMSATimeout)
	}

	// the mesh can launch VMs before recoverState recovers the old ones
	if *f_recover {
		if err := reserveVMIDs(); err != nil {
			return fmt.Errorf("unable to reserve the IDs of previous vms: %w", err)
		}
	}

	bip := net.ParseIP(broadcastIP)
	if bip == nil {
		return fmt.Errorf("invalid broadcast IP %s for meshage", broadcastIP)
	}

	node, messages := meshage.NewNode(host, namespace, degree, bip, port, version.Revision)

	node.SetMSATimeout(msaTimeout)

	return meshageServe(node, &node.Snoop, messages)
}

// meshageServe starts what handles the messages of node, and sets snoop, the
// Snoop field of node. A peer can send a message at once, so the loops start
// last.
func meshageServe(node meshNode, snoop *func(*meshage.Message), messages <-chan *meshage.Message) error {
	meshageNode = node

	if err := iomeshageStart(node); err != nil {
		return err
	}
	*snoop = meshageSnooper // it needs iom
	plumberStart(node)

	go meshageMux(messages)
	go meshageHandler()
	go meshageVMLauncher()

	return nil
}

func meshageMux(messages <-chan *meshage.Message) {
	for m := range messages {
		switch m.Body.(type) {
		case meshageCommand:
			meshageCommandChan <- m
		case meshageResponse:
			meshageResponseChan <- m
		case meshageVMLaunch:
			meshageVMLaunchChan <- m
		case meshageVMResponse:
			meshageVMDeliver(m.Body.(meshageVMResponse))
		case iomeshage.Message:
			iom.Messages <- m
		case miniplumber.Message:
			plumber.Messages <- m
		case meshageLogMessage:
			msg := m.Body.(meshageLogMessage)

			// The mesh logger will never send debug logs, so don't take them into
			// account here.

			switch msg.Level {
			case log.INFO:
				log.Info("[node: %s] %s", msg.From, msg.Log)
			case log.WARN:
				log.Warn("[node: %s] %s", msg.From, msg.Log)
			case log.ERROR:
				log.Error("[node: %s] %s", msg.From, msg.Log)
			case log.FATAL:
				// don't let a fatal log on another node kill this node
				log.Error("[node: %s] %s", msg.From, msg.Log)
			}
		case meshageStatusMessage:
			// defined in status.go
			msg := m.Body.(meshageStatusMessage)

			meshageStatusLock.RLock()

			for _, c := range meshageStatusChans {
				// never block while holding the lock; drop if the consumer is
				// behind or gone
				select {
				case c <- fmt.Sprintf("[%s]: %s", msg.From, msg.Status):
				default:
				}
			}

			meshageStatusLock.RUnlock()
		default:
			if !nsCaptureDeliver(m) {
				log.Errorln("got invalid message!")
			}
		}
	}
}

func meshageSnooper(m *meshage.Message) {
	if reflect.TypeOf(m.Body) == reflect.TypeOf(iomeshage.Message{}) {
		i := m.Body.(iomeshage.Message)
		iom.MITM(&i)
	}
}

// meshageSend sends a command to a list of hosts, returning a channel that the
// responses will be sent to. This is non-blocking -- the channel is created
// and then returned after a couple of sanity checks.
func meshageSend(c *minicli.Command, hosts string) (<-chan minicli.Responses, error) {
	return meshageSendWithin(c, hosts, 0)
}

// errMeshageBusy is the error of meshageSendWithin when another command waits for
// its responses for longer than the limit.
var errMeshageBusy = errors.New("another command waits for the mesh")

// meshageSendWithin is meshageSend with a limit for the wait for other commands,
// and for the wait for the next response, also when there is no mesh timeout. A
// limit of 0 is no limit.
func meshageSendWithin(c *minicli.Command, hosts string, limit time.Duration) (<-chan minicli.Responses, error) {
	recipients, err := ranges.SplitList(hosts)
	if err != nil {
		return nil, err
	}

	for _, r := range recipients {
		if r == Wildcard {
			if len(recipients) > 1 {
				return nil, errors.New("wildcard included amongst list of recipients")
			}

			recipients = meshageNode.BroadcastRecipients()
			break
		}
	}

	// a host that is listed twice sends one response
	seen := map[string]bool{}
	recipients = slices.DeleteFunc(recipients, func(r string) bool {
		twice := seen[r]
		seen[r] = true
		return twice
	})

	if limit == 0 {
		meshageCommandLock.Lock()
	} else {
		for end := time.Now().Add(limit); !meshageCommandLock.TryLock(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				return nil, errMeshageBusy
			}
		}
	}
	out := make(chan minicli.Responses)

	// Build a mesh command from the command, assigning a random ID
	meshageID := rand.Int31()
	meshageCmd := meshageCommand{Command: *c, TID: meshageID}

	go func() {
		defer meshageCommandLock.Unlock()
		defer close(out)

		recipients, err = meshageNode.Set(recipients, meshageCmd)
		if err != nil {
			out <- errResp(err)
			return
		}

		log.Debug("meshage sent, waiting on %d responses", len(recipients))

		// host -> response
		resps := map[string]*minicli.Response{}

		away := meshageAway{}
		poll := time.NewTicker(meshageAwayPoll)
		defer poll.Stop()

		// only a response starts the timeout again, not a look at the mesh
		expired := meshageExpiredWithin(limit)

		// wait on a response from each recipient
	recvLoop:
		for len(resps) < len(recipients) {
			select {
			case resp := <-meshageResponseChan:
				expired = meshageExpiredWithin(limit)

				body := resp.Body.(meshageResponse)
				if body.TID != meshageID {
					log.Warn("invalid TID from response channel: %d", body.TID)
				} else {
					resps[body.Host] = &body.Response
				}
			case <-poll.C:
				mesh := meshageNode.Mesh()
				for _, host := range recipients {
					if resps[host] == nil && away.left(host, mesh) {
						resps[host] = &minicli.Response{
							Host:  host,
							Error: meshageLeft,
						}
					}
				}
			case <-expired:
				// Didn't hear back from any node within the timeout
				break recvLoop
			}
		}

		// Fill in the responses for recipients that timed out
		resp := minicli.Responses{}
		for _, host := range recipients {
			if v, ok := resps[host]; ok {
				resp = append(resp, v)
			} else if host != hostname {
				resp = append(resp, &minicli.Response{
					Host:  host,
					Error: meshageTimedOut,
				})
			}
		}

		out <- resp
	}()

	return out, nil
}

// The errors of meshageSend for a host that did not answer. The host can still run
// the command.
const (
	meshageTimedOut = "timed out"
	meshageLeft     = "left the mesh before it answered"
)

// meshageNoAnswer returns true for an error of meshageSend for a host that did not
// answer.
func meshageNoAnswer(err string) bool {
	return err == meshageTimedOut || err == meshageLeft
}

// A command looks at the mesh every meshageAwayPoll. It waits for a host that is
// away for meshageAwayMin or longer. Tests make them shorter.
var (
	meshageAwayPoll = 10 * time.Second
	meshageAwayMin  = time.Minute
)

// meshageAwayLimit returns how long a command waits for a host that is away. A
// host can need 4.5 MSA periods to come back after its link breaks: 2 until the
// other end closes the link, 1.5 until the next MSA, and 1 until a node uses it.
func meshageAwayLimit() time.Duration {
	const periods = 5

	// -msa can have a value that is too large for this product
	msa := min(uint64(*f_msaTimeout), uint64(math.MaxInt64/(periods*time.Second)))

	return max(meshageAwayMin, periods*time.Duration(msa)*time.Second)
}

// meshageAway has the hosts that are not in the mesh, with the time of the first
// look that did not find them.
type meshageAway map[string]time.Time

// left looks for host in mesh, and returns true when it is away for the limit.
func (a meshageAway) left(host string, mesh map[string][]string) bool {
	if _, ok := mesh[host]; ok {
		delete(a, host)
		return false
	}

	if _, ok := a[host]; !ok {
		a[host] = time.Now()
	}

	return time.Since(a[host]) >= meshageAwayLimit()
}

// meshageLaunchResponse wraps a remote launch response up into a
// minicli.Response. Response is the number of VMs launched, as for local
// launches.
func meshageLaunchResponse(host string, queued *QueuedVMs, body meshageVMResponse) *minicli.Response {
	return &minicli.Response{
		Host:     host,
		Response: strconv.Itoa(len(queued.Names)),
		Error:    strings.Join(body.Errors, "\n"),
	}
}

// meshageLaunch sends a command to a launch VMs on the specified hosts,
// returning a channel for the responses. This is non-blocking -- the channel
// is created and then returned after a couple of sanity checks.
func meshageLaunch(host, namespace string, queued *QueuedVMs) <-chan minicli.Responses {
	out := make(chan minicli.Responses)

	to := []string{host}
	tid, answer := meshageVMWait()
	msg := meshageVMLaunch{
		QueuedVMs: queued,
		Namespace: namespace,
		TID:       tid,
		From:      hostname,
	}

	go func() {
		defer close(out)
		defer meshageVMForget(tid)

		sent, err := meshageNode.Set(to, msg)
		if err == nil && len(sent) == 0 {
			// the mesh skips a host that left, so no response comes
			err = fmt.Errorf("no route to host: %v", host)
		}
		if err != nil {
			out <- errResp(err)
			return
		}

		log.Info("VM schedule sent to %v, waiting on response", host)

		away := meshageAway{}
		poll := time.NewTicker(meshageAwayPoll)
		defer poll.Stop()

		// a look at the mesh does not start the timeout again
		expired := meshageExpired()

		// wait on a response from the client
		for {
			select {
			case body := <-answer:
				out <- minicli.Responses{meshageLaunchResponse(host, queued, body)}
				return
			case <-poll.C:
				if away.left(host, meshageNode.Mesh()) {
					out <- errResp(fmt.Errorf("%v %v", host, meshageLeft))
					return
				}
			case <-expired:
				// Didn't hear back from the node within the timeout
				out <- errResp(fmt.Errorf("timed out waiting for %v to launch VMs", host))
				return
			}
		}
	}()

	return out
}

// meshageVMWait returns a new TID and the channel that gets its response, until
// meshageVMForget.
func meshageVMWait() (int32, <-chan meshageVMResponse) {
	meshageVMWaitersLock.Lock()
	defer meshageVMWaitersLock.Unlock()

	for {
		tid := rand.Int31()
		if _, ok := meshageVMWaiters[tid]; !ok {
			c := make(chan meshageVMResponse, 1)
			meshageVMWaiters[tid] = c
			return tid, c
		}
	}
}

func meshageVMForget(tid int32) {
	meshageVMWaitersLock.Lock()
	defer meshageVMWaitersLock.Unlock()

	delete(meshageVMWaiters, tid)
}

// meshageVMDeliver gives resp to the launch that waits for it. It does not block.
func meshageVMDeliver(resp meshageVMResponse) {
	meshageVMWaitersLock.Lock()
	c, ok := meshageVMWaiters[resp.TID]
	meshageVMWaitersLock.Unlock()

	if !ok {
		log.Warn("no launch waits for the response with TID %d", resp.TID)
		return
	}

	// the channel has room for one response
	select {
	case c <- resp:
	default:
	}
}

// meshageExpired returns a channel that gets a value after the mesh timeout.
func meshageExpired() <-chan time.Time {
	if d := meshageTimeout.Load(); d != 0 {
		return time.After(time.Duration(d))
	}

	return nil
}

// meshageExpiredWithin is meshageExpired with a limit, which has an effect when it
// is shorter than the mesh timeout. A limit of 0 is no limit.
func meshageExpiredWithin(limit time.Duration) <-chan time.Time {
	if d := time.Duration(meshageTimeout.Load()); limit != 0 && (d == 0 || limit < d) {
		return time.After(limit)
	}

	return meshageExpired()
}
