// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/nfnt/resize"
	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/internal/vnc"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// RKVMConfig specifies the upstream VNC server.
type RKVMConfig struct {
	// Hostname or IP address of the standalone VNC server.
	VNCHost string `config:"vnc_host"`

	// TCP port of the standalone VNC server.
	//
	// Default: 5900
	VNCPort uint64 `config:"vnc_port"`
}

type RKVMVM struct {
	*BaseVM
	RKVMConfig
	ProxyPort int
	ns        *Namespace // launch owner, supplied before the VM map is locked
}

var _ VM = (*RKVMVM)(nil)

func NewRKVM(name string, ns *Namespace, config VMConfig) (*RKVMVM, error) {
	if config.VNCHost == "" || config.RKVMConfig.VNCPort == 0 || config.RKVMConfig.VNCPort > 65535 {
		return nil, errors.New("rkvm requires a VNC host and a port in 1-65535")
	}
	if len(config.Networks) != 0 {
		return nil, errors.New("rkvm uses the host network and cannot attach VM networks")
	}
	config.Backchannel = false
	base, err := NewBaseVM(name, ns.Name, config)
	if err != nil {
		return nil, err
	}
	base.Type = RKVM
	return &RKVMVM{BaseVM: base, RKVMConfig: config.RKVMConfig, ns: ns}, nil
}

func (vm *RKVMVM) Launch() error {
	defer vm.lock.Unlock()
	return vm.launch()
}

func (vm *RKVMVM) launch() error {
	if err := os.MkdirAll(vm.instancePath, 0700); err != nil {
		// The state file is unavailable. Keep the launch error in memory
		// so the VM can be flushed or retried without a shutdown worker.
		err = fmt.Errorf("create RKVM instance directory: %w", err)
		vm.State = VM_ERROR
		vm.Tags["error"] = err.Error()
		return err
	}
	alias := filepath.Join(*f_base, "namespaces", vm.Namespace, vm.UUID)
	if target, _ := os.Readlink(alias); target != vm.instancePath {
		if err := vm.createInstancePathAlias(); err != nil {
			return vm.setErrorf("create instance alias: %v", err)
		}
	}
	mustWrite(vm.path("name"), vm.Name)
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		return vm.setErrorf("listen for RKVM connections: %v", err)
	}
	vm.ProxyPort = listener.Addr().(*net.TCPAddr).Port
	name, address, kill := vm.Name, vm.address(), vm.kill
	ns := vm.ns
	ctx, cancel := context.WithCancel(context.Background())
	var handlers sync.WaitGroup
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		vnc.ServeTracked(listener, func(client net.Conn) {
			defer client.Close()
			unwatchClient := context.AfterFunc(ctx, func() { client.Close() })
			defer unwatchClient()
			dialer := net.Dialer{Timeout: 10 * time.Second}
			server, err := dialer.DialContext(ctx, "tcp", address)
			if err != nil {
				log.Warn("rkvm %s: connect to %s: %v", name, address, err)
				return
			}
			defer server.Close()
			unwatchServer := context.AfterFunc(ctx, func() { server.Close() })
			defer unwatchServer()
			vnc.Proxy(client, server, vnc.ProxyOptions{
				Name:              name,
				ExtendedClipboard: true,
				OnMessage:         func(msg vnc.ClientMessage) { ns.Recorder.Route(name, msg) },
			})
		}, &handlers)
	}()
	go func() {
		<-kill
		cancel()
		listener.Close()
		<-serveDone
		handlers.Wait()
		ns.stopVMRecordings(name)
		vm.lock.Lock()
		defer vm.lock.Unlock()
		vm.ProxyPort = 0
		vm.setState(VM_QUIT)
		vm.cond.Broadcast()
	}()
	return nil
}

func (vm *RKVMVM) address() string {
	return net.JoinHostPort(vm.VNCHost, strconv.FormatUint(vm.RKVMConfig.VNCPort, 10))
}

func (vm *RKVMVM) Start() error {
	vm.lock.Lock()
	defer vm.lock.Unlock()

	if vm.State == VM_RUNNING {
		return nil
	}
	if vm.State == VM_QUIT || vm.State == VM_ERROR {
		vm.kill = make(chan bool)
		if err := vm.launch(); err != nil {
			return err
		}
	}
	vm.setState(VM_RUNNING)
	return nil
}

func (vm *RKVMVM) Stop() error {
	vm.lock.Lock()
	defer vm.lock.Unlock()
	if vm.State != VM_RUNNING {
		return vmNotRunning(vm.Name)
	}
	vm.setState(VM_PAUSED)
	return nil
}

func (vm *RKVMVM) Flush() error {
	vm.lock.Lock()
	defer vm.lock.Unlock()
	return vm.BaseVM.Flush()
}

func (vm *RKVMVM) Recover(string, int) error {
	vm.lock.Unlock()
	return errors.New("rkvm recovery is unavailable; launch a new proxy")
}

func (config RKVMConfig) String() string {
	return fmt.Sprintf("RKVM configuration:\nVNC host: %s\nVNC port: %d\n\n", config.VNCHost, config.VNCPort)
}

func (vm *RKVMVM) Copy() VM {
	vm.lock.Lock()
	defer vm.lock.Unlock()
	return &RKVMVM{BaseVM: vm.BaseVM.copy(), RKVMConfig: vm.RKVMConfig, ProxyPort: vm.ProxyPort}
}

func (vm *RKVMVM) String() string {
	return fmt.Sprintf("%s:%d:rkvm", vm.Host, vm.ID)
}

func (vm *RKVMVM) Info(field string) (string, error) {
	if value, err := vm.BaseVM.Info(field); err == nil {
		return value, nil
	}
	vm.lock.Lock()
	defer vm.lock.Unlock()
	switch field {
	case "vnc_port":
		return strconv.Itoa(vm.ProxyPort), nil
	case "vnc_host":
		return vm.VNCHost, nil
	default:
		return vm.RKVMConfig.Info(field)
	}
}

func (vm *RKVMVM) Conflicts(other VM) error {
	switch other := other.(type) {
	case *RKVMVM:
		return vm.BaseVM.conflicts(other.BaseVM)
	case *KvmVM:
		return vm.BaseVM.conflicts(other.BaseVM)
	case *ContainerVM:
		return vm.BaseVM.conflicts(other.BaseVM)
	case *AndroidVM:
		return vm.BaseVM.conflicts(other.BaseVM)
	default:
		return errors.New("unknown VM type")
	}
}

func (*RKVMVM) Connect(*ron.Server, bool) error        { return nil }
func (*RKVMVM) Disconnect(*ron.Server) error           { return nil }
func (*RKVMVM) ProcStats() (map[int]*ProcStats, error) { return nil, nil }

func (vm *RKVMVM) WriteConfig(w io.Writer) error {
	if err := vm.BaseConfig.WriteConfig(w); err != nil {
		return err
	}
	return vm.RKVMConfig.WriteConfig(w)
}

func (vm *RKVMVM) Screenshot(size int) ([]byte, error) {
	if vm.GetState() != VM_RUNNING {
		return nil, vmNotRunning(vm.Name)
	}
	frame, err := vnc.Screenshot(vm.address())
	if err != nil {
		return nil, err
	}
	if size > 0 {
		frame = resize.Thumbnail(uint(size), uint(size), frame, resize.Bilinear)
	}
	var result bytes.Buffer
	err = png.Encode(&result, frame)
	return result.Bytes(), err
}
