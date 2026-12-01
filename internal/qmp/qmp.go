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

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var ERR_READY = errors.New("qmp is not ready")

type Conn struct {
	socket       string // path to unix domain socket to connect to
	conn         net.Conn
	dec          *json.Decoder
	enc          *json.Encoder
	messageSync  chan map[string]interface{}
	messageAsync chan map[string]interface{}
	ready        bool
}

// return an asynchronous message, blocking until one shows up
func (q *Conn) Message() map[string]interface{} {
	return <-q.messageAsync
}

// Connect to a qmp socket.
func Dial(s string) (Conn, error) {
	var q Conn
	err := q.connect(s)
	return q, err
}

func (q *Conn) connect(s string) error {
	log.Debug("qmp connect: %v", s)

	q.socket = s
	conn, err := net.Dial("unix", q.socket)
	if err != nil {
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

	v = map[string]interface{}{
		"execute": "qmp_capabilities",
	}
	err = q.enc.Encode(&v)
	if err != nil {
		conn.Close()
		return err
	}

	v, err = q.read()
	if err != nil {
		conn.Close()
		return err
	}
	if !success(v) {
		conn.Close()
		return errors.New("failed success")
	}

	go q.reader()

	q.ready = true

	return nil
}

func success(v map[string]interface{}) bool {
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

func (q *Conn) Raw(input string) (string, error) {
	log.Debug("qmp write: %v", input)
	if !q.ready {
		return "", ERR_READY
	}
	_, err := q.conn.Write([]byte(input))
	if err != nil {
		return "", err
	}
	v := <-q.messageSync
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
	err := q.write(s)
	if err != nil {
		return nil, err
	}
	v := <-q.messageSync
	status := v["return"]
	if status == nil {
		return nil, errors.New("received nil status")
	}
	return status.(map[string]interface{}), nil
}

func (q *Conn) Start() error {
	if !q.ready {
		return ERR_READY
	}
	s := map[string]interface{}{
		"execute": "cont",
	}
	err := q.write(s)
	if err != nil {
		return err
	}
	v := <-q.messageSync
	if !success(v) {
		return errors.New("could not start VM")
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
	err := q.write(s)
	if err != nil {
		return err
	}
	v := <-q.messageSync
	if !success(v) {
		return errors.New("could not stop VM")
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
	err := q.write(s)
	if err != nil {
		return err
	}
	v := <-q.messageSync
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
	err := q.write(s)
	if err != nil {
		return err
	}
	v := <-q.messageSync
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
	err := q.write(s)
	if err != nil {
		return err
	}
	v := <-q.messageSync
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
	err := q.write(s)
	if err != nil {
		return err
	}
	v := <-q.messageSync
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
	err := q.write(s)
	if err != nil {
		return err
	}
	v := <-q.messageSync
	if !success(v) {
		return errors.New("screendump")
	}
	return nil
}

// execute sends a command and returns the "return" member of the reply. It
// returns the error that QEMU reports, and an error when the connection closes.
func (q *Conn) execute(command string, args map[string]interface{}) (interface{}, error) {
	if !q.ready {
		return nil, ERR_READY
	}
	s := map[string]interface{}{
		"execute": command,
	}
	if args != nil {
		s["arguments"] = args
	}
	if err := q.write(s); err != nil {
		return nil, err
	}

	v, ok := <-q.messageSync
	if !ok {
		return nil, fmt.Errorf("%v: qmp connection closed", command)
	}
	if e, ok := v["error"]; ok {
		if m, ok := e.(map[string]interface{}); ok {
			if desc, ok := m["desc"].(string); ok {
				return nil, fmt.Errorf("%v: %v", command, desc)
			}
		}
		return nil, fmt.Errorf("%v: %v", command, e)
	}
	r, ok := v["return"]
	if !ok {
		return nil, fmt.Errorf("%v: reply has no return: %v", command, v)
	}
	return r, nil
}

// BlockdevAdd adds a block node with the blockdev-add options.
func (q *Conn) BlockdevAdd(options map[string]interface{}) error {
	_, err := q.execute("blockdev-add", options)
	return err
}

// BlockdevDel removes the block node that blockdev-add added.
func (q *Conn) BlockdevDel(node string) error {
	_, err := q.execute("blockdev-del", map[string]interface{}{
		"node-name": node,
	})
	return err
}

// BlockdevBackup starts the job id that copies device to the target node with
// the sync mode. The job stays in query-jobs after it concludes, until
// JobDismiss removes it.
func (q *Conn) BlockdevBackup(id, device, target, sync string) error {
	_, err := q.execute("blockdev-backup", map[string]interface{}{
		"job-id":       id,
		"device":       device,
		"target":       target,
		"sync":         sync,
		"auto-dismiss": false,
	})
	return err
}

// QueryJobs returns the jobs that QEMU has.
func (q *Conn) QueryJobs() ([]interface{}, error) {
	r, err := q.execute("query-jobs", nil)
	if err != nil {
		return nil, err
	}
	jobs, ok := r.([]interface{})
	if !ok {
		return nil, fmt.Errorf("query-jobs: unexpected reply: %v", r)
	}
	return jobs, nil
}

// JobDismiss removes the concluded job id.
func (q *Conn) JobDismiss(id string) error {
	_, err := q.execute("job-dismiss", map[string]interface{}{
		"id": id,
	})
	return err
}

func (q *Conn) MigrateDisk(path string) error {
	if !q.ready {
		return ERR_READY
	}
	s := map[string]interface{}{
		"execute": "migrate",
		"arguments": map[string]interface{}{
			"uri": fmt.Sprintf("exec:cat > %v", path),
		},
	}
	err := q.write(s)
	if err != nil {
		return err
	}
	v := <-q.messageSync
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
	err := q.write(s)
	if err != nil {
		return nil, err
	}
	v := <-q.messageSync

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
	err := q.write(s)
	if err != nil {
		return nil, err
	}
	v := <-q.messageSync
	status := v["return"]
	if status == nil {
		return nil, errors.New("received nil status")
	}
	return status.([]interface{}), nil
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
	err := q.write(s)
	if err != nil {
		return "", err
	}
	v := <-q.messageSync
	response := v["return"]
	if response == nil {
		return "", errors.New("received nil response")
	}
	return response.(string), nil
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
