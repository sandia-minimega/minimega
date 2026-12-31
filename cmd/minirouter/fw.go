package main

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func init() {
	minicli.Register(&minicli.Handler{
		Patterns: []string{
			"fw <default,> <accept,drop>",
			"fw <accept,drop,reject> <in,out> <index> <dst> <proto>",
			"fw <accept,drop,reject> <in,out> <index> <src> <dst> <proto>",
			"fw chain <chain> <default,> action <accept,drop,reject>",
			"fw chain <chain> action <accept,drop,reject> <dst> <proto>",
			"fw chain <chain> action <accept,drop,reject> <src> <dst> <proto>",
			"fw chain <chain> apply <in,out> <index>",
			"fw <flush,>",
		},
		Call: handleFW,
	})
}

// firewall is the filter table of the router, for IPv4 and IPv6. The "fw"
// commands only change this config; fwCommit loads it.
type firewall struct {
	policy string   // of the FORWARD chain
	chains []string // custom chains
	rules  []fwRule // in config order
}

type fwRule struct {
	version int    // IP version of the addresses, 0 for both
	line    string // as iptables-restore reads it
}

var (
	fwData    = newFirewall()
	fwChanged bool // since the last fwCommit
)

// newFirewall returns the config after "fw flush": it accepts all traffic.
func newFirewall() *firewall {
	f := &firewall{policy: "ACCEPT", chains: []string{"ESTABLISHED"}}
	for _, p := range []struct {
		version int
		proto   string
	}{{0, "tcp"}, {0, "udp"}, {4, "icmp"}, {6, "icmpv6"}} {
		f.add(p.version, "ESTABLISHED", "-p", p.proto, "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED", "-j", "ACCEPT")
	}
	f.add(0, "ESTABLISHED", "-j", "RETURN")
	f.add(0, "FORWARD", "-j", "ESTABLISHED")
	return f
}

func (f *firewall) add(version int, chain string, args ...string) {
	f.rules = append(f.rules, fwRule{version, "-A " + chain + " " + strings.Join(args, " ")})
}

func (f *firewall) addChain(name string) {
	if !slices.Contains([]string{"INPUT", "FORWARD", "OUTPUT"}, name) && !slices.Contains(f.chains, name) {
		f.chains = append(f.chains, name)
	}
}

// fwPolicies returns the lines of the built-in chains.
func fwPolicies(forward string) []string {
	// INPUT and OUTPUT always accept, which keeps neighbor discovery, router
	// advertisements, and OSPF working: a router does not forward these.
	return []string{":INPUT ACCEPT [0:0]", ":FORWARD " + forward + " [0:0]", ":OUTPUT ACCEPT [0:0]"}
}

// lines returns the chains and the rules of an IP version.
func (f *firewall) lines(version int) []string {
	var lines []string
	for _, c := range f.chains {
		lines = append(lines, ":"+c+" - [0:0]")
	}
	for _, r := range f.rules {
		if r.version == 0 || r.version == version {
			lines = append(lines, r.line)
		}
	}

	return lines
}

// load replaces the whole filter table of an IP version in one step.
func (f *firewall) load(version int) error {
	program := map[int]string{4: "iptables", 6: "ip6tables"}[version]
	lines := f.lines(version)

	if fwRestore(program, append(fwPolicies(f.policy), lines...)) == nil {
		return nil
	}

	// iptables rejects the whole table for one bad line. To find it, add each
	// line alone to an empty table, with the policy last so nothing is open early.
	if err := fwRestore(program, fwPolicies("DROP")); err != nil {
		return fmt.Errorf("loading the IPv%v firewall: %v", version, err)
	}
	for _, l := range append(lines, ":FORWARD "+f.policy+" [0:0]") {
		if err := fwRestore(program, []string{l}, "--noflush"); err != nil {
			log.Error("adding %v rule (%s) %v", program, l, err)
		}
	}

	return nil
}

// acceptsAll reports if the firewall has no rule for an IP version.
func (f *firewall) acceptsAll(version int) bool {
	empty := newFirewall()

	return f.policy == empty.policy && slices.Equal(f.lines(version), empty.lines(version))
}

func fwRestore(program string, lines []string, args ...string) error {
	cmd := exec.Command(program+"-restore", args...)
	cmd.Stdin = strings.NewReader("*filter\n" + strings.Join(lines, "\n") + "\nCOMMIT\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %v", err, string(out))
	}

	return nil
}

// fwCommit loads the firewall if a command changed it. It has no command of
// its own, since an older minimega would not send one.
func fwCommit() {
	if !fwChanged {
		return
	}
	fwChanged = false

	if err := fwData.load(4); err != nil {
		log.Errorln(err)
	}
	if !fwData.acceptsAll(6) {
		if err := fwData.load(6); err != nil {
			log.Errorln(err)
		}
		return
	}

	// with no IPv6 rules, the table may be the user's own: remove it only if
	// minirouter loaded it, which the ESTABLISHED chain shows
	if exec.Command("ip6tables", "-S", "ESTABLISHED").Run() == nil {
		if err := fwRestore("ip6tables", fwPolicies("ACCEPT")); err != nil {
			log.Error("removing the IPv6 firewall: %v", err)
		}
	}
}

func handleFW(c *minicli.Command, r chan<- minicli.Responses) {
	defer func() {
		r <- nil
	}()

	fwChanged = true
	if err := fwCommand(c); err != nil {
		log.Errorln(err)
	}
}

func fwCommand(c *minicli.Command) error {
	for k, v := range c.StringArgs {
		// iptables-restore would read these as extra arguments or lines
		if strings.ContainsFunc(v, unicode.IsSpace) || strings.ContainsAny(v, "\"'\\") {
			return fmt.Errorf("malformed %v: %q", k, v)
		}
	}

	chain := c.StringArgs["chain"]
	switch chain {
	case "":
	case "ACCEPT", "DROP", "REJECT", "RETURN", "QUEUE":
		// an older minimega sends these, and a jump to one performs the action
		return fmt.Errorf("fw chain name %v is reserved: iptables has an action with this name", chain)
	default:
		fwData.addChain(chain)
	}

	var target string
	for _, action := range []string{"accept", "drop", "reject"} {
		if c.BoolArgs[action] {
			target = strings.ToUpper(action)
		}
	}

	var rule []string
	if c.BoolArgs["in"] || c.BoolArgs["out"] {
		iface, err := fwInterface(c.StringArgs["index"])
		if err != nil {
			return err
		}
		if c.BoolArgs["in"] {
			rule = []string{"-i", iface}
		} else {
			rule = []string{"-o", iface}
		}
	}

	switch {
	case c.BoolArgs["flush"]:
		log.Debug("flushing firewall")
		fwData = newFirewall()
	case c.BoolArgs["default"] && chain == "":
		fwData.policy = target
	case c.BoolArgs["default"]:
		fwData.add(0, chain, "-j", target)
	case target == "": // apply
		fwData.add(0, "FORWARD", append(rule, "-j", chain)...)
	default:
		version, match, err := fwMatch(c)
		if err != nil {
			return err
		}
		if chain == "" {
			chain = "FORWARD"
		}
		fwData.add(version, chain, append(append(rule, match...), "-j", target)...)
	}

	return nil
}

// fwInterface returns the name of the interface at index, which can be lo.
func fwInterface(index string) (string, error) {
	if index == "lo" {
		return index, nil
	}

	idx, err := strconv.Atoi(index)
	if err != nil {
		return "", fmt.Errorf("converting interface index: %v", err)
	}
	iface, err := findEth(idx)
	if err != nil {
		return "", fmt.Errorf("getting interface name for index: %v", err)
	}

	return iface, nil
}

// fwMatch returns the iptables arguments for the protocol, source, and
// destination of a rule, and the IP version of the addresses.
func fwMatch(c *minicli.Command) (version int, match []string, err error) {
	proto := c.StringArgs["proto"]

	for _, side := range []struct{ name, value, addr, port string }{
		{"source", c.StringArgs["src"], "-s", "--sport"},
		{"destination", c.StringArgs["dst"], "-d", "--dport"},
	} {
		if side.value == "" {
			continue
		}

		v, addr, port, err := splitFWAddr(side.value)
		if err != nil {
			return 0, nil, fmt.Errorf("malformed %v", side.name)
		}
		if version != 0 && v != version {
			return 0, nil, errors.New("source and destination must both be IPv4 or both be IPv6")
		}
		version = v
		match = append(match, side.addr, addr)

		if addr != side.value {
			if _, err := strconv.Atoi(port); err != nil {
				return 0, nil, fmt.Errorf("converting %v port: %v", side.name, err)
			}

			if proto == "" {
				return 0, nil, errors.New("must specify proto when specifying ports")
			}

			match = append(match, side.port, port)
		}
	}

	if version == 6 && proto == "icmp" {
		proto = "icmpv6"
	}
	if proto != "" {
		match = append([]string{"-p", proto}, match...)
	}

	return version, match, nil
}

// splitFWAddr splits address, address:port, or [address]:port (IPv6 only)
// into IP version, address, and port.
func splitFWAddr(s string) (version int, addr, port string, err error) {
	if isIPv6Net(s) {
		return 6, s, "", nil
	}
	if !strings.Contains(s, ":") {
		return 4, s, "", nil
	}

	addr, port, err = net.SplitHostPort(s)
	if strings.HasPrefix(s, "[") {
		if err == nil && !isIPv6Net(addr) {
			err = fmt.Errorf("not an IPv6 address: %v", addr)
		}
		return 6, addr, port, err
	}

	return 4, addr, port, err
}

// isIPv6Net reports if s is an IPv6 address or CIDR.
func isIPv6Net(s string) bool {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Addr().Is6()
	}
	ip, err := netip.ParseAddr(s)

	return err == nil && ip.Is6() && ip.Zone() == ""
}
