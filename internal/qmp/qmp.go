// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

// A qemu qmp wrapper. qmp will connect to qmp unix domain sockets associated with running instances of qemu.
package qmp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var (
	ERR_READY = errors.New("qmp is not ready")

	// ErrTimeout is the error of a command that QEMU did not answer in time. QEMU
	// can still run the command later.
	ErrTimeout = errors.New("QEMU did not answer")

	// ErrBusy is the error of a command that was not sent, because QEMU still has
	// to answer the command before it.
	ErrBusy = errors.New("QEMU is busy")
)

// The time limits for the answer to a command. They are variables so that tests
// can shorten them.
var (
	// ReplyLimit is for a command that QEMU answers at once.
	ReplyLimit = time.Minute

	// LongReplyLimit is for a command that can wait for a disk, and for a command
	// whose error is expensive on a slow host, such as the start of a VM.
	LongReplyLimit = 10 * time.Minute
)

type Conn struct {
	socket       string // path to unix domain socket to connect to
	conn         net.Conn
	dec          *json.Decoder
	enc          *json.Encoder
	messageSync  chan map[string]interface{}
	messageAsync chan map[string]interface{}
	ready        bool

	// late is the command whose answer did not come in time. The caller lets only
	// one command run at a time, so the next answer is for this command.
	late string
}

// return an asynchronous message, blocking until one shows up
func (q *Conn) Message() map[string]interface{} {
	return <-q.messageAsync
}

// Connect to a qmp socket.
func Dial(s string) (Conn, error) {
	return DialDeadline(s, time.Time{})
}

// DialDeadline is Dial with an absolute time limit for the handshake. A zero
// deadline is no limit. The deadline has no effect on a Conn that is ready.
func DialDeadline(s string, deadline time.Time) (Conn, error) {
	var q Conn
	err := q.connect(s, deadline)
	return q, err
}

func (q *Conn) connect(s string, deadline time.Time) error {
	log.Debug("qmp connect: %v", s)

	q.socket = s
	conn, err := net.Dial("unix", q.socket)
	if err != nil {
		return err
	}
	if err := conn.SetDeadline(deadline); err != nil {
		conn.Close()
		return err
	}
	q.conn = conn
	q.dec = json.NewDecoder(q.conn)
	q.enc = json.NewEncoder(q.conn)
	q.messageSync = make(chan map[string]interface{}, 1024)
	q.messageAsync = make(chan map[string]interface{}, 1024)

	// upon connecting we should get the qmp version etc.
	v, err := q.read()
	if err != nil {
		conn.Close()
		return err
	}

	// unique, so that the answer to an earlier handshake does not have it
	id := fmt.Sprintf("minimega-%d", time.Now().UnixNano())
	v = map[string]interface{}{
		"execute": "qmp_capabilities",
		"id":      id,
	}
	err = q.enc.Encode(&v)
	if err != nil {
		conn.Close()
		return err
	}

	v, err = q.handshakeReply(id)
	if err != nil {
		conn.Close()
		return err
	}
	delete(v, "id")
	if !success(v) {
		conn.Close()
		return errors.New("failed success")
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return err
	}

	go q.reader()

	q.ready = true

	return nil
}

// handshakeReply reads until the answer with the id comes. QEMU can first send
// events, and the answer to a command of an earlier connection, which is skipped.
func (q *Conn) handshakeReply(id string) (map[string]interface{}, error) {
	for {
		v, err := q.read()
		if err != nil {
			return nil, err
		}

		switch {
		case v["event"] != nil:
			// nothing reads the events yet, so do not wait for space
			select {
			case q.messageAsync <- v:
			default:
				log.Warn("qmp dropped the event %v of the handshake", v["event"])
			}
		case v["id"] == id:
			return v, nil
		default:
			log.Info("qmp skipped the answer to an earlier command")
		}
	}
}

func success(v map[string]interface{}) bool {
	if v == nil {
		return false
	}
	for k, e := range v {
		if k != "return" {
			return false
		}
		switch t := e.(type) {
		case map[string]interface{}:
			if len(t) != 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (q *Conn) read() (map[string]interface{}, error) {
	var v map[string]interface{}
	err := q.dec.Decode(&v)
	if err != nil {
		return nil, err
	}
	log.Debug("qmp read: %#v", v)
	return v, nil
}

func (q *Conn) write(v map[string]interface{}) error {
	log.Debug("qmp write: %#v", v)
	if !q.ready {
		return ERR_READY
	}
	err := q.enc.Encode(&v)
	return err
}

// request sends the command v and returns its answer. The answer is nil when the
// connection ends.
func (q *Conn) request(v map[string]interface{}, limit time.Duration) (map[string]interface{}, error) {
	if err := q.dropLate(); err != nil {
		return nil, err
	}
	if err := q.write(v); err != nil {
		return nil, err
	}

	name, _ := v["execute"].(string)
	return q.reply(name, limit)
}

// dropLate removes the answer to a command that reached its limit. It returns an
// error when that answer is not there yet.
func (q *Conn) dropLate() error {
	if q.late == "" {
		return nil
	}

	select {
	case <-q.messageSync:
		q.late = ""
		return nil
	default:
		return fmt.Errorf("%w: it still has to answer %v", ErrBusy, q.late)
	}
}

// reply waits for the answer to the command name. A limit of 0 is no limit.
func (q *Conn) reply(name string, limit time.Duration) (map[string]interface{}, error) {
	var expired <-chan time.Time
	if limit > 0 {
		timer := time.NewTimer(limit)
		defer timer.Stop()
		expired = timer.C
	}

	select {
	case v := <-q.messageSync:
		return v, nil
	case <-expired:
		q.late = name
		return nil, fmt.Errorf("%w %v within %v", ErrTimeout, name, limit)
	}
}

// rawCommand returns the name and the time limit of a command of the user. The
// time of a memory dump and of an HMP command depends on the VM, so they have none.
func rawCommand(input string) (string, time.Duration) {
	var v struct {
		Execute string `json:"execute"`
	}
	if err := json.Unmarshal([]byte(input), &v); err != nil || v.Execute == "" {
		return "the command", LongReplyLimit
	}

	switch {
	case strings.HasPrefix(v.Execute, "query-"), v.Execute == "system_powerdown", v.Execute == "system_reset":
		return v.Execute, ReplyLimit
	case v.Execute == "human-monitor-command", v.Execute == "dump-guest-memory", v.Execute == "memsave", v.Execute == "pmemsave":
		return v.Execute, 0
	}

	return v.Execute, LongReplyLimit
}

// checkRaw returns an error when the input is not one JSON object. QEMU does not
// answer null or an object with no end, and it can answer other input more than one
// time.
func checkRaw(input string) error {
	var v map[string]json.RawMessage
	if err := json.Unmarshal([]byte(input), &v); err != nil {
		return fmt.Errorf("the QMP command must be one JSON object: %w", err)
	} else if v == nil {
		return errors.New("the QMP command must be one JSON object, not null")
	}

	return nil
}

func (q *Conn) Raw(input string) (string, error) {
	log.Debug("qmp write: %v", input)
	if err := checkRaw(input); err != nil {
		return "", err
	}
	if !q.ready {
		return "", ERR_READY
	}
	if err := q.dropLate(); err != nil {
		return "", err
	}
	_, err := q.conn.Write([]byte(input))
	if err != nil {
		return "", err
	}
	v, err := q.reply(rawCommand(input))
	if err != nil {
		return "", err
	}
	status := v["return"]
	if status == nil {
		return "", errors.New("received nil status")
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	err = enc.Encode(&v)
	if err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (q *Conn) Status() (map[string]interface{}, error) {
	if !q.ready {
		return nil, ERR_READY
	}
	s := map[string]interface{}{
		"execute": "query-status",
	}
	v, err := q.request(s, ReplyLimit)
	if err != nil {
		return nil, err
	}
	status := v["return"]
	if status == nil {
		return nil, errors.New("received nil status")
	}
	r, ok := status.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("invalid query-status response: %v", v)
	}
	return r, nil
}

// refused returns the error msg for the reply v of a command that failed, with
// the text of QEMU when v has one.
func refused(msg string, v map[string]interface{}) error {
	e, _ := v["error"].(map[string]interface{})
	if desc, _ := e["desc"].(string); desc != "" {
		return fmt.Errorf("%v: %v", msg, desc)
	}
	return errors.New(msg)
}

func (q *Conn) Start() error {
	if !q.ready {
		return ERR_READY
	}
	s := map[string]interface{}{
		"execute": "cont",
	}
	v, err := q.request(s, LongReplyLimit)
	if err != nil {
		return err
	}
	if !success(v) {
		return refused("could not start VM", v)
	}
	return nil
}

func (q *Conn) Stop() error {
	if !q.ready {
		return ERR_READY
	}
	s := map[string]interface{}{
		"execute": "stop",
	}
	v, err := q.request(s, LongReplyLimit)
	if err != nil {
		return err
	}
	if !success(v) {
		return refused("could not stop VM", v)
	}
	return nil
}

func (q *Conn) BlockdevEject(device string, force bool) error {
	if !q.ready {
		return ERR_READY
	}
	s := map[string]interface{}{
		"execute": "eject",
		"arguments": map[string]interface{}{
			"device": device,
			"force":  force,
		},
	}
	v, err := q.request(s, ReplyLimit)
	if err != nil {
		return err
	}
	if !success(v) {
		return fmt.Errorf("eject failed: %v", v)
	}
	return nil
}

func (q *Conn) BlockdevChange(device, path string) error {
	if !q.ready {
		return ERR_READY
	}
	s := map[string]interface{}{
		"execute": "blockdev-change-medium",
		"arguments": map[string]interface{}{
			"device":   device,
			"filename": path,
		},
	}
	v, err := q.request(s, ReplyLimit)
	if err != nil {
		return err
	}
	if !success(v) {
		return fmt.Errorf("change failed: %v", v)
	}
	return nil
}

func (q *Conn) Pmemsave(path string, size uint64) error {
	if !q.ready {
		return ERR_READY
	}
	s := map[string]interface{}{
		"execute": "pmemsave",
		"arguments": map[string]interface{}{
			"val":      0,
			"size":     size,
			"filename": path,
		},
	}
	v, err := q.request(s, LongReplyLimit)
	if err != nil {
		return err
	}
	if !success(v) {
		return errors.New("pmemsave")
	}
	return nil
}

func (q *Conn) BlockdevSnapshot(path, device string) error {
	if !q.ready {
		return ERR_READY
	}
	s := map[string]interface{}{
		"execute": "blockdev-snapshot",
		"arguments": map[string]interface{}{
			"device":        device,
			"snapshot-file": path,
			"format":        "raw",
		},
	}
	v, err := q.request(s, LongReplyLimit)
	if err != nil {
		return err
	}
	if !success(v) {
		return errors.New("blockdev_snapshot")
	}
	return nil
}

func (q *Conn) Screendump(path string) error {
	if !q.ready {
		return ERR_READY
	}
	s := map[string]interface{}{
		"execute": "screendump",
		"arguments": map[string]interface{}{
			"filename": fmt.Sprintf("%v", path),
		},
	}
	v, err := q.request(s, ReplyLimit)
	if err != nil {
		return err
	}
	if !success(v) {
		return errors.New("screendump")
	}
	return nil
}

func (q *Conn) SaveDisk(path, device string) error {
	if !q.ready {
		return ERR_READY
	}
	s := map[string]interface{}{
		"execute": "drive-backup",
		"arguments": map[string]interface{}{
			"device": device,
			"sync":   "top",
			"target": path,
		},
	}
	v, err := q.request(s, LongReplyLimit)
	if err != nil {
		return err
	}
	if !success(v) {
		return errors.New("error in qmp SaveDisk")
	}
	return nil
}

// ShellQuote quotes path for the shell that runs an "exec:" URI. It returns a
// path with no character that is special to the shell as it is.
func ShellQuote(path string) string {
	if path != "" && !strings.ContainsAny(path, " \t\n|&;<>()$`\\\"'*?[]{}#~!^") {
		return path
	}

	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

func (q *Conn) MigrateDisk(path string) error {
	if !q.ready {
		return ERR_READY
	}
	s := map[string]interface{}{
		"execute": "migrate",
		"arguments": map[string]interface{}{
			"uri": fmt.Sprintf("exec:cat > %v", ShellQuote(path)),
		},
	}
	v, err := q.request(s, LongReplyLimit)
	if err != nil {
		return err
	}
	if !success(v) {
		return errors.New("migrate")
	}
	return nil
}

func (q *Conn) QueryMigrate() (map[string]interface{}, error) {
	if !q.ready {
		return nil, ERR_READY
	}
	s := map[string]interface{}{
		"execute": "query-migrate",
	}
	v, err := q.request(s, ReplyLimit)
	if err != nil {
		return nil, err
	}

	status, ok := v["return"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("invalid query-migrate response: %v", v)
	}
	return status, nil
}

func (q *Conn) QueryBlock() ([]interface{}, error) {
	if !q.ready {
		return nil, ERR_READY
	}
	s := map[string]interface{}{
		"execute": "query-block",
	}
	v, err := q.request(s, ReplyLimit)
	if err != nil {
		return nil, err
	}
	status := v["return"]
	if status == nil {
		return nil, errors.New("received nil status")
	}
	r, ok := status.([]interface{})
	if !ok {
		return nil, fmt.Errorf("invalid query-block response: %v", v)
	}
	return r, nil
}

func (q *Conn) QueryBlockJobs() ([]interface{}, error) {
	if !q.ready {
		return nil, ERR_READY
	}
	s := map[string]interface{}{
		"execute": "query-block-jobs",
	}
	v, err := q.request(s, LongReplyLimit)
	if err != nil {
		return nil, err
	}

	status := v["return"]
	if status == nil {
		return nil, errors.New("received nil status")
	}
	r, ok := status.([]interface{})
	if !ok {
		return nil, fmt.Errorf("invalid query-block-jobs response: %v", v)
	}
	return r, nil
}

func (q *Conn) HumanMonitorCommand(command string) (string, error) {
	if !q.ready {
		return "", ERR_READY
	}
	s := map[string]interface{}{
		"execute": "human-monitor-command",
		"arguments": map[string]interface{}{
			"command-line": command,
		},
	}
	v, err := q.request(s, ReplyLimit)
	if err != nil {
		return "", err
	}
	response := v["return"]
	if response == nil {
		return "", errors.New("received nil response")
	}
	r, ok := response.(string)
	if !ok {
		return "", fmt.Errorf("invalid human-monitor-command response: %v", v)
	}
	return r, nil
}

func (q *Conn) DriveAdd(id, file string) (string, error) {
	if !q.ready {
		return "", ERR_READY
	}
	arg := fmt.Sprintf("drive_add 0 id=%v,if=none,file=%v", id, file)
	resp, err := q.HumanMonitorCommand(arg)
	return resp, err
}

func (q *Conn) USBDeviceAdd(id, bus, serial string) (string, error) {
	if !q.ready {
		return "", ERR_READY
	}
	arg := fmt.Sprintf("device_add usb-storage,id=%v,drive=%v,bus=%v", id, id, bus)
	if serial != "" {
		arg = fmt.Sprintf("device_add usb-storage,id=%v,drive=%v,bus=%v,serial=%v", id, id, bus, serial)
	}
	resp, err := q.HumanMonitorCommand(arg)
	return resp, err
}

func (q *Conn) NetDevAdd(devType, id, ifname string) (string, error) {
	if !q.ready {
		return "", ERR_READY
	}
	arg := fmt.Sprintf("netdev_add type=%v,id=%v,ifname=%v,script=no,downscript=no", devType, id, ifname)
	log.Debugln("sending qmp command: ", arg)
	resp, err := q.HumanMonitorCommand(arg)
	return resp, err
}

func (q *Conn) NicAdd(id, netdevID, bus, driver, mac string) (string, error) {
	if !q.ready {
		return "", ERR_READY
	}
	//arg := fmt.Sprintf("device_add id=%v,netdev=%v,bus=%v,addr=%v,driver=%v,mac=%v", id, netdevID, bus, addr, driver, mac)
	arg := fmt.Sprintf("device_add id=%v,netdev=%v,bus=%v,driver=%v,mac=%v", id, netdevID, bus, driver, mac)
	log.Debugln("sending qmp command: ", arg)
	resp, err := q.HumanMonitorCommand(arg)
	return resp, err
}

func (q *Conn) USBDeviceDel(id string) (string, error) {
	if !q.ready {
		return "", ERR_READY
	}
	arg := fmt.Sprintf("device_del %v", id)
	resp, err := q.HumanMonitorCommand(arg)
	return resp, err
}

func (q *Conn) DriveDel(id string) (string, error) {
	if !q.ready {
		return "", ERR_READY
	}
	arg := fmt.Sprintf("drive_del %v", id)
	resp, err := q.HumanMonitorCommand(arg)
	return resp, err
}

func (q *Conn) reader() {
	for {
		v, err := q.read()
		if err != nil {
			close(q.messageAsync)
			close(q.messageSync)
			break
		}
		// split asynchronous and synchronous events.
		if v["event"] != nil {
			q.messageAsync <- v
		} else {
			q.messageSync <- v
		}
	}
}
