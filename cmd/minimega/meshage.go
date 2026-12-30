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
	"strconv"
	"strings"
	"sync"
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
	Errors   []string // Errors from launch, can't actually encode error type
	Launched int      // number of VMs that launched
	TID      int32    // unique ID for command/response pair
}

// meshageBulkCells is the number of table cells above which a response uses
// the bulk link.
const meshageBulkCells = 10000

// meshageBulkBytes is the size of the text and data of a response above which
// the response uses the bulk link.
const meshageBulkBytes = 64 << 10

var (
	meshageNode *meshage.Node

	meshageCommandChan  = make(chan *meshage.Message, 1024)
	meshageResponseChan = make(chan *meshage.Message, 1024)
	meshageVMLaunchChan = make(chan *meshage.Message, 1024)

	// meshageVMResponses has a channel for each launch that waits for its
	// meshageVMResponse, indexed by TID
	meshageVMResponses     = map[int32]chan meshageVMResponse{}
	meshageVMResponsesLock sync.Mutex

	meshageTimeout = time.Duration(math.MaxInt64) // default is no timeout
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
	bip := net.ParseIP(broadcastIP)
	if bip == nil {
		return fmt.Errorf("invalid broadcast IP %s for meshage", broadcastIP)
	}

	meshageNode = meshage.NewNode(host, namespace, degree, msaTimeout, bip, port, version.Revision)

	meshageWire(meshageNode, meshageNode.Messages)
	go meshageHandler()
	go meshageVMLauncher()

	return iomeshageStart(meshageNode)
}

// meshageWire sets the callbacks of node and starts the readers of messages,
// which returns the channel of a class. Tests replace messages.
func meshageWire(node *meshage.Node, messages func(meshage.Class) <-chan *meshage.Message) {
	node.Snoop = meshageSnooper
	node.Classify = meshageClassify

	// One mux for each class, so that a full channel of one class does not
	// stop the messages of the other classes.
	for _, class := range []meshage.Class{meshage.Control, meshage.Bulk, meshage.Log} {
		go meshageMux(messages(class))
	}
}

// meshageClassify returns the link class for a message body.
func meshageClassify(body interface{}) meshage.Class {
	switch body := body.(type) {
	case meshageLogMessage:
		return meshage.Log
	case iomeshage.Message, meshageVMLaunch, nscapture.Batch:
		return meshage.Bulk
	case meshageResponse:
		cells := 0
		for _, row := range body.Tabular {
			cells += len(row)
		}
		// for example, the image of vm screenshot
		data, _ := body.Data.([]byte)
		if cells > meshageBulkCells || len(body.Response.Response)+len(body.Error)+len(data) > meshageBulkBytes {
			return meshage.Bulk
		}
	}

	return meshage.Control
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
			meshageVMResponseDeliver(m.Body.(meshageVMResponse))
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

	meshageCommandLock.Lock()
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

		// wait on a response from each recipient
	recvLoop:
		for len(resps) < len(recipients) {
			select {
			case resp := <-meshageResponseChan:
				body := resp.Body.(meshageResponse)
				if body.TID != meshageID {
					log.Warn("invalid TID from response channel: %d", body.TID)
				} else {
					resps[body.Host] = &body.Response
				}
			case <-time.After(meshageTimeout):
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
					Error: "timed out",
				})
			}
		}

		out <- resp
	}()

	return out, nil
}

// meshageLaunchResponse wraps a remote launch response up into a
// minicli.Response. Response is the number of VMs launched, as for local
// launches.
func meshageLaunchResponse(host string, body meshageVMResponse) *minicli.Response {
	return &minicli.Response{
		Host:     host,
		Response: strconv.Itoa(body.Launched),
		Error:    strings.Join(body.Errors, "\n"),
	}
}

// meshageLaunch sends a command to a launch VMs on the specified hosts,
// returning a channel for the responses. This is non-blocking -- the channel
// is created and then returned after a couple of sanity checks.
func meshageLaunch(host, namespace string, queued *QueuedVMs) <-chan minicli.Responses {
	out := make(chan minicli.Responses)

	tid, wait := meshageVMResponseWait()

	to := []string{host}
	msg := meshageVMLaunch{
		QueuedVMs: queued,
		Namespace: namespace,
		TID:       tid,
		From:      hostname,
	}

	go func() {
		defer close(out)
		defer meshageVMResponseDone(tid)

		if _, err := meshageNode.Set(to, msg); err != nil {
			out <- errResp(err)
			return
		}

		log.Info("VM schedule sent to %v, waiting on response", host)

		// wait on a response from the client
		select {
		case body := <-wait:
			out <- minicli.Responses{meshageLaunchResponse(host, body)}
		case <-time.After(meshageTimeout):
			// Didn't hear back from any node within the timeout
			log.Error("timed out waiting for %v to launch VMs", host)
		}
	}()

	return out
}

// meshageVMResponseWait returns a new TID and the channel that gets the
// meshageVMResponse with that TID.
func meshageVMResponseWait() (int32, <-chan meshageVMResponse) {
	meshageVMResponsesLock.Lock()
	defer meshageVMResponsesLock.Unlock()

	for {
		tid := rand.Int31()
		if _, ok := meshageVMResponses[tid]; ok {
			continue
		}

		c := make(chan meshageVMResponse, 1)
		meshageVMResponses[tid] = c

		return tid, c
	}
}

// meshageVMResponseDone stops the wait for the response with tid.
func meshageVMResponseDone(tid int32) {
	meshageVMResponsesLock.Lock()
	defer meshageVMResponsesLock.Unlock()

	delete(meshageVMResponses, tid)
}

// meshageVMResponseDeliver sends resp to the launch that waits for it.
func meshageVMResponseDeliver(resp meshageVMResponse) {
	meshageVMResponsesLock.Lock()
	c, ok := meshageVMResponses[resp.TID]
	delete(meshageVMResponses, resp.TID)
	meshageVMResponsesLock.Unlock()

	if !ok {
		log.Warn("invalid TID from VM response: %d", resp.TID)
		return
	}

	c <- resp
}
