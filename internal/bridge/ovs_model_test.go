// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package bridge

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// modelPort is a port of ovsModel: a tap with one interface, or a bond.
type modelPort struct {
	tag    int
	ifaces []string
	typ    string // type of the one interface
}

// ovsModel answers ovs-vsctl as Open vSwitch does, for one bridge. One call is
// one transaction: it changes nothing when one of its parts fails.
type ovsModel struct {
	t      *testing.T
	bridge string
	cmds   *fakeCommands

	// fail reports whether a part of a transaction must fail, when it is set
	fail func(cmd []string) bool

	mu      sync.Mutex
	ports   map[string]modelPort
	mirrors map[string]string // output port by mirror name
}

// useOVSModel makes the package talk to a new ovsModel of bridge.
func useOVSModel(t *testing.T, bridge string) *ovsModel {
	t.Helper()

	m := &ovsModel{
		t:       t,
		bridge:  bridge,
		cmds:    useFakeCommands(t),
		ports:   map[string]modelPort{},
		mirrors: map[string]string{},
	}
	ovsExec = m.exec

	return m
}

func (m *ovsModel) portNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Sorted(maps.Keys(m.ports))
}

func (m *ovsModel) port(name string) (modelPort, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	p, ok := m.ports[name]
	return p, ok
}

func (m *ovsModel) mirrorNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Sorted(maps.Keys(m.mirrors))
}

func (m *ovsModel) exec(args []string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.cmds.add("ovs-vsctl " + strings.Join(args, " "))

	tx := &modelTx{m: m, ports: maps.Clone(m.ports), mirrors: maps.Clone(m.mirrors), ids: map[string]string{},
		newIfaces: map[string]bool{}, newPorts: map[string]modelPort{}}

	var out strings.Builder
	for len(args) > 0 {
		part := args
		if i := slices.Index(args, "--"); i >= 0 {
			part, args = args[:i], args[i+1:]
		} else {
			args = nil
		}
		if len(part) == 0 {
			continue
		}

		s, err := tx.run(part)
		if err != nil {
			return "ovs-vsctl: " + err.Error(), exitStatus(1)
		}
		out.WriteString(s)
	}

	m.ports, m.mirrors = tx.ports, tx.mirrors

	return out.String(), nil
}

// modelTx is one transaction on copies of the state of an ovsModel.
type modelTx struct {
	m       *ovsModel
	ports   map[string]modelPort
	mirrors map[string]string
	ids     map[string]string // row name by --id

	// newIfaces and newPorts are created rows that no bridge has yet
	newIfaces map[string]bool
	newPorts  map[string]modelPort
}

// conflict returns the error of ovs-vsctl when a port or interface has name.
func (tx *modelTx) conflict(kind, name string) error {
	for p, v := range tx.ports {
		switch {
		case p == name:
			return fmt.Errorf("cannot create %s named %s because a port named %s already exists on bridge %s", kind, name, name, tx.m.bridge)
		case slices.Contains(v.ifaces, name):
			return fmt.Errorf("cannot create %s named %s because an interface named %s already exists on bridge %s", kind, name, name, tx.m.bridge)
		}
	}

	return nil
}

// row returns an error when table has no row name.
func (tx *modelTx) row(table, name string) error {
	var ok bool
	switch table {
	case "port":
		_, ok = tx.ports[name]
	case "interface":
		for _, p := range tx.ports {
			ok = ok || slices.Contains(p.ifaces, name)
		}
	case "mirror":
		_, ok = tx.mirrors[name]
	}
	if !ok {
		return fmt.Errorf("no row %q in table %s", name, strings.ToUpper(table[:1])+table[1:])
	}

	return nil
}

func (tx *modelTx) setTag(port string, columns []string) {
	for _, v := range columns {
		if s, ok := strings.CutPrefix(v, "tag="); ok {
			tag, err := strconv.Atoi(s)
			if err != nil {
				tx.m.t.Fatalf("ovsModel: bad tag in %q", columns)
			}
			p := tx.ports[port]
			p.tag = tag
			tx.ports[port] = p
		}
	}
}

// modelName returns the name of the column name=<name>. ovs-vsctl takes any name
// in quotes, and refuses some characters in a name with no quotes.
func modelName(column string) (string, error) {
	name := strings.TrimPrefix(column, "name=")
	if strings.HasPrefix(name, `"`) {
		return strconv.Unquote(name)
	}
	if strings.ContainsAny(name, ":=[ ") {
		return "", fmt.Errorf("%s: trailing garbage", column)
	}

	return name, nil
}

func (tx *modelTx) run(cmd []string) (string, error) {
	var ifExists bool
	var id string
	for len(cmd) > 0 && strings.HasPrefix(cmd[0], "--") {
		ifExists = ifExists || cmd[0] == "--if-exists"
		if v, ok := strings.CutPrefix(cmd[0], "--id="); ok {
			id = v
		}
		cmd = cmd[1:]
	}

	if tx.m.fail != nil && tx.m.fail(cmd) {
		return "", errors.New("injected")
	}

	// the verb, and the table in lower case for the database commands
	key := cmd[0]
	if len(cmd) > 2 && slices.Contains([]string{"set", "get", "create", "add", "remove"}, key) {
		key += " " + strings.ToLower(cmd[1])
	}
	onBridge := len(cmd) > 1 && cmd[1] == tx.m.bridge || len(cmd) > 2 && cmd[2] == tx.m.bridge

	switch {
	case key == "add-port" && len(cmd) > 2 && onBridge:
		if err := tx.conflict("a port", cmd[2]); err != nil {
			return "", err
		}
		tx.ports[cmd[2]] = modelPort{ifaces: cmd[2:3]}
		tx.setTag(cmd[2], cmd[3:])
		return "", nil

	case key == "add-bond" && len(cmd) < 5:
		return "", errors.New("'add-bond' command requires at least 4 arguments")

	case key == "add-bond" && onBridge:
		if err := tx.conflict("a port", cmd[2]); err != nil {
			return "", err
		}
		for _, iface := range cmd[3:] {
			if err := tx.conflict("an interface", iface); err != nil {
				return "", err
			}
		}
		tx.ports[cmd[2]] = modelPort{ifaces: slices.Clone(cmd[3:])}
		return "", nil

	case key == "port-to-br" && len(cmd) == 2:
		if _, ok := tx.ports[cmd[1]]; !ok {
			return "", fmt.Errorf("no port named %s", cmd[1])
		}
		return tx.m.bridge + "\n", nil

	case key == "del-port" && len(cmd) == 3 && onBridge:
		if _, ok := tx.ports[cmd[2]]; !ok && !ifExists {
			return "", fmt.Errorf("no port named %s", cmd[2])
		}
		delete(tx.ports, cmd[2])
		for name, out := range tx.mirrors {
			if out == cmd[2] {
				tx.mirrors[name] = ""
			}
		}
		return "", nil

	case key == "set port" || key == "set interface":
		if err := tx.row(strings.ToLower(cmd[1]), cmd[2]); err != nil {
			return "", err
		}
		for _, v := range cmd[3:] {
			if typ, ok := strings.CutPrefix(v, "type="); ok && key == "set interface" {
				p := tx.ports[cmd[2]]
				p.typ = typ
				tx.ports[cmd[2]] = p
			}
		}
		if key == "set port" {
			tx.setTag(cmd[2], cmd[3:])
		}
		return "", nil

	case key == "get interface" && len(cmd) == 4 && cmd[3] == "type":
		if err := tx.row("interface", cmd[2]); err != nil {
			return "", err
		}
		if typ := tx.ports[cmd[2]].typ; typ != "" {
			return typ + "\n", nil
		}
		return "\"\"\n", nil

	case key == "get interface" && len(cmd) == 4 && cmd[3] == "name":
		if err := tx.row("interface", cmd[2]); err != nil && ifExists {
			return "", nil
		} else if err != nil {
			return "", err
		}
		return cmd[2] + "\n", nil

	case key == "get port" || key == "get interface" || key == "get mirror":
		if err := tx.row(strings.ToLower(cmd[1]), cmd[2]); err != nil {
			return "", err
		}
		tx.ids[id] = cmd[2]
		return "", nil

	case key == "create interface" && len(cmd) == 3:
		name, err := modelName(cmd[2])
		if err != nil {
			return "", err
		}
		if err := tx.conflict("an interface", name); err != nil {
			return "", err
		}
		tx.ids[id] = name
		tx.newIfaces[name] = true
		return "", nil

	case key == "create port" && len(cmd) == 4:
		name, err := modelName(cmd[2])
		if err != nil {
			return "", err
		}
		if err := tx.conflict("a port", name); err != nil {
			return "", err
		}
		iface := tx.ids[strings.TrimPrefix(cmd[3], "interfaces=")]
		if !tx.newIfaces[iface] {
			return "", fmt.Errorf("no new interface for %q", cmd[3])
		}
		tx.ids[id] = name
		tx.newPorts[name] = modelPort{ifaces: []string{iface}}
		return "", nil

	case key == "add bridge" && len(cmd) == 5 && onBridge && cmd[3] == "ports":
		name := tx.ids[cmd[4]]
		p, ok := tx.newPorts[name]
		if !ok {
			return "", fmt.Errorf("no new port for %q", cmd[4])
		}
		tx.ports[name] = p
		return "", nil

	case key == "create mirror":
		var name, out string
		for _, v := range cmd[2:] {
			k, s, _ := strings.Cut(v, "=")
			switch strings.ReplaceAll(k, "_", "-") {
			case "name":
				name = s
			case "output-port":
				out = tx.ids[s]
			}
		}
		tx.ids[id] = name
		tx.mirrors[name] = out
		return "", nil

	case key == "add bridge" && len(cmd) == 5 && onBridge && cmd[3] == "mirrors":
		return "", tx.row("mirror", tx.ids[cmd[4]])

	case key == "remove bridge" && len(cmd) == 5 && onBridge && cmd[3] == "mirrors":
		delete(tx.mirrors, tx.ids[cmd[4]])
		return "", nil

	case key == "remove port" && len(cmd) == 5 && cmd[3] == "interfaces":
		if err := tx.row("port", cmd[2]); err != nil {
			return "", err
		}
		p := tx.ports[cmd[2]]
		p.ifaces = slices.DeleteFunc(slices.Clone(p.ifaces), func(s string) bool { return s == tx.ids[cmd[4]] })
		if len(p.ifaces) == 0 {
			return "", fmt.Errorf("constraint violation: port %s must have an interface", cmd[2])
		}
		tx.ports[cmd[2]] = p
		return "", nil

	case key == "add mirror" || key == "remove mirror":
		return "", tx.row("mirror", cmd[2])

	case key == "get bridge" && len(cmd) == 4 && onBridge && cmd[3] == "mirrors":
		var uuids []string
		for i := range len(tx.mirrors) {
			uuids = append(uuids, fmt.Sprintf("u%d", i))
		}
		return "[" + strings.Join(uuids, ", ") + "]\n", nil
	}

	tx.m.t.Fatalf("ovsModel: unknown command %q", cmd)

	return "", nil
}
