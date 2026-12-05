// Package meshheal holds the pure logic of mesh self-healing: the expected
// host list, the per-host state machine and the relaunch flag helpers. It
// does no network I/O and starts no process.
package meshheal

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Source values say where a host came from.
const (
	SourceDeploy = "deploy"
	SourceExpect = "expect"
)

// Host is one expected mesh node. The ssh user and sudo settings are not part
// of it. Flags can hold paths, so heal.json is written with mode 0600.
type Host struct {
	SSHName       string   `json:"ssh_name"`
	MeshName      string   `json:"mesh_name,omitempty"`
	Flags         []string `json:"flags,omitempty"`
	VMCount       int      `json:"vm_count,omitempty"`
	Namespaces    []string `json:"namespaces,omitempty"`
	Paused        bool     `json:"paused,omitempty"`
	Source        string   `json:"source"`
	RelaunchOptIn bool     `json:"relaunch_opt_in,omitempty"`
	Reason        string   `json:"reason,omitempty"` // why MeshName is empty
}

// List is the set of expected hosts. It is safe for concurrent use.
type List struct {
	mu     sync.Mutex
	saveMu sync.Mutex // one Save at a time, so an old snapshot cannot win
	hosts  []Host
}

// ValidName reports whether s is safe as an ssh host or user name: not empty,
// no leading "-" (ssh would read it as an option) and no white space.
func ValidName(s string) bool {
	return s != "" && s[0] != '-' && !strings.ContainsAny(s, " \t\r\n")
}

type listFile struct {
	Hosts []Host `json:"hosts"`
}

// find returns the index of the host with this ssh name, or -1.
func (l *List) find(ssh string) int {
	for i := range l.hosts {
		if l.hosts[i].SSHName == ssh {
			return i
		}
	}
	return -1
}

// Expect adds hosts by ssh name with source "expect". Known hosts and empty
// names are skipped. It returns the names it refused because ValidName is
// false.
func (l *List) Expect(hosts []string) (rejected []string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" || l.find(h) >= 0 {
			continue
		}
		if !ValidName(h) {
			rejected = append(rejected, h)
			continue
		}
		l.hosts = append(l.hosts, Host{SSHName: h, Source: SourceExpect})
	}
	return rejected
}

// Clear removes every host.
func (l *List) Clear() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.hosts = nil
}

// RecordDeploy notes hosts that deploy launch started. A known host gets the
// new flags and source "deploy", because the latest launch is what runs. It
// returns the names it refused because ValidName is false.
func (l *List) RecordDeploy(hosts, flags []string) (rejected []string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if !ValidName(h) {
			rejected = append(rejected, h)
			continue
		}
		i := l.find(h)
		if i < 0 {
			l.hosts = append(l.hosts, Host{SSHName: h})
			i = len(l.hosts) - 1
		}
		l.hosts[i].Source = SourceDeploy
		l.hosts[i].Flags = append([]string(nil), flags...)
	}
	return rejected
}

// stripDomain returns the first label of a host name. An IP address is
// returned as is.
func stripDomain(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if net.ParseIP(name) != nil {
		return name
	}
	if i := strings.IndexByte(name, '.'); i >= 0 {
		return name[:i]
	}
	return name
}

// MapMesh sets MeshName on hosts that have none, by matching the ssh name to
// a mesh name with the domain removed. It returns the ssh names that still
// have no mesh name. A host that cannot be mapped gets a Reason. A mesh name
// maps to one host only: the first host wins. A name that is already mapped
// is not checked again, because a dead host is not in meshNames.
func (l *List) MapMesh(meshNames []string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	used := map[string]string{} // mesh name -> ssh name
	for _, h := range l.hosts {
		if h.MeshName != "" {
			used[h.MeshName] = h.SSHName
		}
	}

	var unmapped []string
	for i := range l.hosts {
		h := &l.hosts[i]
		if h.MeshName == "" {
			want := stripDomain(h.SSHName)
			h.Reason = "no mesh node matches"
			if net.ParseIP(want) != nil {
				h.Reason = "ip address, no name to match"
			}
			for _, m := range meshNames {
				if stripDomain(m) != want {
					continue
				}
				if other, ok := used[m]; ok {
					h.Reason = "mesh name " + m + " is used by " + other
					continue
				}
				h.MeshName, h.Reason = m, ""
				used[m] = h.SSHName
				break
			}
		}
		if h.MeshName == "" {
			unmapped = append(unmapped, h.SSHName)
		}
	}
	return unmapped
}

// Snapshot returns a deep copy of the hosts.
func (l *List) Snapshot() []Host {
	l.mu.Lock()
	defer l.mu.Unlock()

	out := make([]Host, len(l.hosts))
	for i, h := range l.hosts {
		h.Flags = append([]string(nil), h.Flags...)
		h.Namespaces = append([]string(nil), h.Namespaces...)
		out[i] = h
	}
	return out
}

// update runs fn on the named host. It reports whether the host exists.
func (l *List) update(ssh string, fn func(*Host)) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	i := l.find(ssh)
	if i < 0 {
		return false
	}
	fn(&l.hosts[i])
	return true
}

// SetPaused pauses or resumes a host. It reports whether the host exists.
func (l *List) SetPaused(ssh string, paused bool) bool {
	return l.update(ssh, func(h *Host) { h.Paused = paused })
}

// SetVMCount stores the last known VM count of a host.
func (l *List) SetVMCount(ssh string, n int) bool {
	return l.update(ssh, func(h *Host) { h.VMCount = n })
}

// SetNamespaces stores the namespaces of a host.
func (l *List) SetNamespaces(ssh string, ns []string) bool {
	return l.update(ssh, func(h *Host) { h.Namespaces = append([]string(nil), ns...) })
}

// Load replaces the list with the content of the file at path. A missing
// file gives an empty list and no error.
func (l *List) Load(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		l.Clear()
		return nil
	}
	if err != nil {
		return err
	}

	var f listFile
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.hosts = f.Hosts
	return nil
}

// Save writes the list to path. It writes a temp file in the same
// directory, then renames it, so a reader never sees a partial file. The
// mode is 0600.
func (l *List) Save(path string) error {
	l.saveMu.Lock()
	defer l.saveMu.Unlock()

	data, err := json.MarshalIndent(listFile{Hosts: l.Snapshot()}, "", "  ")
	if err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op after a good rename

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := syncFile(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}

	// Sync the directory so the rename survives a power loss.
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return syncFile(d)
}

// syncFile flushes f to disk. Tests replace it to see the calls.
var syncFile = func(f *os.File) error { return f.Sync() }
