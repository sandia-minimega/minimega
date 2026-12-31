// Copyright 2016-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// routerLogLevel is the default log level of a router.
const routerLogLevel = "error"

type Router struct {
	vm           VM
	IPs          [][]string     // positional ip address (index 0 is the first listed network in vm config net)
	Loopbacks    map[int]string //loopback where it takes index number from interface command as key
	logLevel     string
	updateIPs    bool // the guest must remove its old IPs first
	dhcp         map[string]*dhcp
	dns          map[string][]string
	upstream     string
	dnsmasq      []string // raw dnsmasq config lines, in the order they were added
	gw           string
	rad          map[string]bool // using a bool placeholder here for later RAD options
	staticRoutes map[string]string
	namedRoutes  map[string]map[string]string
	ospfRoutes   map[string]*ospf
	bgpRoutes    map[string]*bgp
	routerID     string
	fw           *fw

	// ipsCommand is the ID of the cc command that applies the last commit, or
	// 0 if that commit does not flush the IPs
	ipsCommand int
}

type ospf struct {
	area       string
	interfaces map[string]map[string]string
	prefixes   map[string]bool
}

type dhcp struct {
	addr    string
	low     string
	high    string
	netmask string
	router  string
	dns     string
	static  map[string]string
	relay   []string // DHCP servers to relay requests on addr to
}

type bgp struct {
	processName    string
	localIP        string
	localAS        int
	neighborIP     string
	neighborAs     int
	routeReflector bool
	exportNetworks map[string]bool
}

type fw struct {
	defaultAction string
	rules         [][]*fwRule // firewall rule per network interface index
	chains        map[string]*fwChain
}

type fwChain struct {
	defaultAction string
	rules         []*fwRule
}

type fwRule struct {
	in     bool // if true then in, if false then out - not used for chain rules
	src    string
	dst    string
	proto  string
	action string // will be accept/drop/reject, or the name of a chain
}

func (r fwRule) ToString(chain string) string {
	if chain == "" {
		chain = "outgoing"
		if r.in {
			chain = "incoming"
		}
	}

	src := r.src
	if src == "" {
		src = "<any>"
	}

	dst := r.dst
	if dst == "" {
		dst = "<any>"
	}

	proto := r.proto
	if proto == "" {
		proto = "<any>"
	}

	return fmt.Sprintf("%s: %s --> %s via %s -> %s", chain, src, dst, proto, r.action)
}

// NewRouter creates a new router with a given number of interfaces,
// initializing all the maps and setting sane defaults.
func NewRouter(i int) *Router {
	r := &Router{
		IPs:          make([][]string, i),
		Loopbacks:    make(map[int]string),
		logLevel:     routerLogLevel,
		updateIPs:    true, // the guest can have addresses from before "clear router"
		dhcp:         make(map[string]*dhcp),
		dns:          make(map[string][]string),
		rad:          make(map[string]bool),
		staticRoutes: make(map[string]string),
		namedRoutes:  make(map[string]map[string]string),
		ospfRoutes:   make(map[string]*ospf),
		bgpRoutes:    make(map[string]*bgp),
		routerID:     "0.0.0.0",

		fw: &fw{
			defaultAction: "accept",
			rules:         make([][]*fwRule, i),
			chains:        make(map[string]*fwChain),
		},
	}
	return r
}

// Create a new router for vm, or returns an existing router if it already
// exists
func (ns *Namespace) FindOrCreateRouter(vm VM) *Router {
	log.Debug("FindOrCreateRouter: %v", vm)

	if r := ns.FindRouter(vm); r != nil {
		return r
	}

	id := vm.GetID()
	r := NewRouter(len(vm.GetNetworks()))
	r.vm = vm

	ns.routers[id] = r

	vm.SetTag("minirouter", fmt.Sprintf("%v", id))

	return r
}

// FindRouter returns an existing router if it exists, otherwise nil. It adds an
// empty entry for each interface the VM gained since the last router command.
func (ns *Namespace) FindRouter(vm VM) *Router {
	r := ns.routers[vm.GetID()]
	if r == nil {
		return nil
	}

	if n := len(vm.GetNetworks()) - len(r.IPs); n > 0 {
		r.IPs = append(r.IPs, make([][]string, n)...)
		r.fw.rules = append(r.fw.rules, make([][]*fwRule, n)...)
	}

	return r
}

// ToString for Router Object
func (r *Router) String() string {
	// create output
	var o bytes.Buffer
	// IP config
	fmt.Fprintf(&o, "IPs:\n")
	for i, v := range r.IPs {
		fmt.Fprintf(&o, "Network: %v: %v\n", i, v)
	}

	if len(r.Loopbacks) > 0 {
		var keys []string
		for _, k := range r.Loopbacks {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Fprintf(&o, "Loopback IPs:\n")
		for _, l := range keys {
			fmt.Fprintf(&o, "%v\n", l)
		}
	}

	fmt.Fprintln(&o)
	// DHCP config
	if len(r.dhcp) > 0 {
		var keys []string
		for k := range r.dhcp {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			d := r.dhcp[k]
			fmt.Fprintf(&o, "%v\n", d)
		}
	}
	// DNS Config
	if len(r.dns) > 0 {
		fmt.Fprintf(&o, "DNS:\n")
		var keys []string
		for k := range r.dns {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, ip := range keys {
			hosts := r.dns[ip]
			for _, host := range hosts {
				fmt.Fprintf(&o, "%v\t%v\n", ip, host)
			}
		}
		fmt.Fprintln(&o)
	}

	if r.upstream != "" {
		fmt.Fprintf(&o, "Upstream DNS: %v\n", r.upstream)
	}

	if len(r.dnsmasq) > 0 {
		fmt.Fprintf(&o, "Custom dnsmasq config:\n")
		for _, line := range r.dnsmasq {
			fmt.Fprintf(&o, "%v\n", line)
		}
		fmt.Fprintln(&o)
	}

	if r.gw != "" {
		fmt.Fprintf(&o, "Default Gateway: %v\n", r.gw)
	}

	if len(r.rad) > 0 {
		fmt.Fprintf(&o, "Router Advertisements:\n")
		var keys []string
		for k := range r.rad {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, subnet := range keys {
			fmt.Fprintf(&o, "%v\n", subnet)
		}
		fmt.Fprintln(&o)
	}
	// Static route config
	if len(r.staticRoutes) > 0 {
		fmt.Fprintf(&o, "Static Routes:\n")
		var keys []string
		for k := range r.staticRoutes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, network := range keys {
			fmt.Fprintf(&o, "%v\t%v\n", network, r.staticRoutes[network])
		}
		fmt.Fprintln(&o)
	}

	if len(r.namedRoutes) > 0 {
		fmt.Fprintf(&o, "Named Static Routes:\n")
		var names []string
		for k := range r.namedRoutes {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			fmt.Fprintf(&o, "%v\n", name)
			for _, network := range slices.Sorted(maps.Keys(r.namedRoutes[name])) {
				nh := r.namedRoutes[name][network]
				if nh != "" {
					nh = "\t" + nh
				}
				fmt.Fprintf(&o, "\t%v%v\n", network, nh)
			}
		}
		fmt.Fprintln(&o)
	}
	// OSPF route config
	if len(r.ospfRoutes) > 0 {
		var keys []string
		for k := range r.ospfRoutes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			ospfRoute := r.ospfRoutes[k]
			fmt.Fprintf(&o, "%v\n", ospfRoute)
		}
	}
	// BGP route config
	if len(r.bgpRoutes) > 0 {
		var keys []string
		for k := range r.bgpRoutes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			bgpRoute := r.bgpRoutes[k]
			fmt.Fprintf(&o, "%v\n", bgpRoute)
		}
	}
	// Firewall config
	if r.vm == nil || r.vm.GetType() != CONTAINER {
		if len(r.fw.rules) > 0 {
			fmt.Fprintf(&o, "Firewall Rules:\n")

			for index, rules := range r.fw.rules {
				for _, rule := range rules {
					fmt.Fprintf(&o, "  (iface %d) %s\n", index, rule.ToString(""))
				}
			}

			fmt.Fprintf(&o, "  Default Action: %s\n", r.fw.defaultAction)
		}

		if len(r.fw.chains) > 0 {
			fmt.Fprintf(&o, "Firewall Chains:\n")

			for _, name := range slices.Sorted(maps.Keys(r.fw.chains)) {
				chain := r.fw.chains[name]
				for _, rule := range chain.rules {
					fmt.Fprintf(&o, "  %s\n", rule.ToString(name))
				}

				fmt.Fprintf(&o, "  Default Action (%s): %s\n", name, chain.defaultAction)
			}
		}
	}

	if r.vm != nil {
		lines := strings.Split(r.vm.Tag("minirouter_log"), "\n")
		fmt.Fprintln(&o, "Log:")
		for _, v := range lines {
			fmt.Fprintf(&o, "\t%v\n", v)
		}
	}

	return o.String()
}

// Write config performs the write operation to the Router configfile
func (r *Router) writeConfig(out io.Writer) error {
	// w keeps the first write error for Flush
	w := bufio.NewWriter(out)

	// log level
	fmt.Fprintf(w, "log level %v\n", r.logLevel)

	// only flush the ips if they changed from the last commit in order to
	// avoid upsetting existing connections the device may have
	if r.updateIPs {
		fmt.Fprintf(w, "ip flush\n") // no need to manage state - just start over
	}
	// always write the ips: a rebooted guest runs only the last commit, and a
	// running guest keeps the ips it already has
	for i, j := range r.IPs {
		for _, k := range j {
			fmt.Fprintf(w, "ip add %v %v\n", i, k)
		}
	}
	for _, v := range r.Loopbacks {
		fmt.Fprintf(w, "ip add lo %v\n", v)
	}

	// dnsmasq
	fmt.Fprintf(w, "dnsmasq flush\n")
	for _, d := range r.dhcp {
		if d.low != "" {
			fmt.Fprintf(w, "dnsmasq dhcp range %v %v %v\n", d.addr, d.low, d.high)
		}
		if d.netmask != "" {
			fmt.Fprintf(w, "dnsmasq dhcp netmask %v %v\n", d.addr, d.netmask)
		}
		for _, server := range d.relay {
			fmt.Fprintf(w, "dnsmasq dhcp relay %v %v\n", d.addr, server)
		}
		if d.router != "" {
			fmt.Fprintf(w, "dnsmasq dhcp option router %v %v\n", d.addr, d.router)
		}
		if d.dns != "" {
			fmt.Fprintf(w, "dnsmasq dhcp option dns %v %v\n", d.addr, d.dns)
		}
		for mac, ip := range d.static {
			fmt.Fprintf(w, "dnsmasq dhcp static %v %v %v\n", d.addr, mac, ip)
		}
	}
	for ip, hosts := range r.dns {
		for _, host := range hosts {
			fmt.Fprintf(w, "dnsmasq dns %v %v\n", ip, host)
		}
	}
	if r.upstream != "" {
		fmt.Fprintf(w, "dnsmasq upstream %v\n", r.upstream)
	}
	if r.gw != "" {
		fmt.Fprintf(w, "route add default gw %v\n", r.gw)
	} else {
		fmt.Fprintf(w, "route del default\n")
	}
	for subnet := range r.rad {
		fmt.Fprintf(w, "dnsmasq ra %v\n", subnet)
	}
	for _, line := range r.dnsmasq {
		fmt.Fprint(w, dnsmasqCustomCmd(line))
	}
	fmt.Fprintf(w, "dnsmasq commit\n")

	// bird
	fmt.Fprintf(w, "bird flush\n")
	for network, nh := range r.staticRoutes {
		if nh == "0" {
			nh = "null"
		}
		fmt.Fprintf(w, "bird static %v %v %v\n", network, nh, "null")
	}
	for name, network := range r.namedRoutes {
		for nt, nh := range network {
			if nh == "" {
				nh = "null"
			}
			fmt.Fprintf(w, "bird static %v %v %v\n", nt, nh, name)
		}
	}
	for _, o := range r.ospfRoutes {
		for iface, options := range o.interfaces {
			// ensure interface is created, even if there are no options
			fmt.Fprintf(w, "bird ospf %v %v\n", o.area, iface)
			// set all the options
			for k, v := range options {
				fmt.Fprintf(w, "bird ospf %v %v %v %v\n", o.area, iface, forceQuoteArg(k), forceQuoteArg(v))
			}
		}
		for filter := range o.prefixes {
			fmt.Fprintf(w, "bird ospf %v filter %v\n", o.area, filter)
		}
	}
	for _, b := range r.bgpRoutes {
		fmt.Fprintf(w, "bird bgp %v local %v %v\n", b.processName, b.localIP, b.localAS)
		fmt.Fprintf(w, "bird bgp %v neighbor %v %v\n", b.processName, b.neighborIP, b.neighborAs)
		if b.routeReflector {
			fmt.Fprintf(w, "bird bgp %v rrclient\n", b.processName)
		}
		for net := range b.exportNetworks {
			fmt.Fprintf(w, "bird bgp %v filter %v\n", b.processName, net)
		}
	}

	// bird6 rejects the ID 0.0.0.0. Without an ID, the guest picks its own.
	if id := r.setRouterID(); id != "0.0.0.0" {
		fmt.Fprintf(w, "bird routerid %v\n", id)
	}
	fmt.Fprintf(w, "bird commit\n")

	// ***** firewall stuff ***** //

	// can only apply firewall rules to VMs
	if r.vm != nil && r.vm.GetType() != CONTAINER {
		fmt.Fprintln(w, "fw flush") // no need to manage firewall state - just start over
		fmt.Fprintf(w, "fw default %s\n", r.fw.defaultAction)

		for name, chain := range r.fw.chains {
			for _, rule := range chain.rules {
				cmd := fmt.Sprintf("fw chain %s action %s", name, rule.action)

				if rule.src != "" {
					cmd = fmt.Sprintf("%s %s", cmd, rule.src)
				}

				cmd = fmt.Sprintf("%s %s %s", cmd, rule.dst, rule.proto)

				fmt.Fprintln(w, cmd)
			}

			fmt.Fprintf(w, "fw chain %s default action %s\n", name, chain.defaultAction)
		}

		for i, rules := range r.fw.rules {
			for _, rule := range rules {
				if rule.src == "" && rule.dst == "" && rule.proto == "" {
					cmd := fmt.Sprintf("fw chain %s apply", rule.action)

					if rule.in {
						cmd = fmt.Sprintf("%s in %d", cmd, i)
					} else {
						cmd = fmt.Sprintf("%s out %d", cmd, i)
					}

					fmt.Fprintln(w, cmd)
					continue
				}

				cmd := fmt.Sprintf("fw %s", rule.action)

				if rule.in {
					cmd = fmt.Sprintf("%s in %d", cmd, i)
				} else {
					cmd = fmt.Sprintf("%s out %d", cmd, i)
				}

				if rule.src != "" {
					cmd = fmt.Sprintf("%s %s", cmd, rule.src)
				}

				cmd = fmt.Sprintf("%s %s %s", cmd, rule.dst, rule.proto)

				fmt.Fprintln(w, cmd)
			}
		}
	}

	return w.Flush()
}

// ipsPending reports if the last commit flushes the IPs and the guest is not
// known to have run it. The user can delete its cc commands, which have prefix.
func (r *Router) ipsPending(cc *ron.Server, prefix string) bool {
	if r.ipsCommand == 0 {
		return false
	}

	c := cc.GetCommand(r.ipsCommand)

	return c == nil || c.Prefix != prefix || !slices.Contains(c.CheckedIn, r.vm.GetUUID())
}

// writeConfigFile keeps the old file on error: the last commit's commands can
// still send it. The caller must hold routersMu: the temporary name is fixed.
func (r *Router) writeConfigFile(name string) (err error) {
	tmp := filepath.Join(filepath.Dir(name), ".tmp-"+filepath.Base(name))

	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(tmp)
		}
	}()

	if err := r.writeConfig(f); err != nil {
		return err
	}

	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	return os.Rename(tmp, name)
}

// checkBGP returns an error for a BGP process without a local or a neighbor
// address. BIRD rejects its whole config if a process has only one side.
func (r *Router) checkBGP() error {
	for _, name := range slices.Sorted(maps.Keys(r.bgpRoutes)) {
		b := r.bgpRoutes[name]
		if b.localIP == "" {
			return fmt.Errorf("bgp process %v has no local address", name)
		}
		if b.neighborIP == "" {
			return fmt.Errorf("bgp process %v has no neighbor address", name)
		}
	}

	return nil
}

// dhcpListenTags matches a listen address with only tags after it.
var dhcpListenTags = regexp.MustCompile(`^[^,]*(,tag:[^,]*)*$`)

// checkDHCP rejects DHCP settings that, combined across commands, make dnsmasq
// reject its whole config.
func (r *Router) checkDHCP() error {
	for _, addr := range slices.Sorted(maps.Keys(r.dhcp)) {
		d := r.dhcp[addr]

		// the guest gets no line, or writes only the relay lines
		if len(d.relay) > 0 || d.low+d.netmask+d.router+d.dns == "" && len(d.static) == 0 {
			continue
		}

		// the guest uses the listen address as a tag, and as the range if none is set
		if ip, err := netip.ParseAddr(addr); (err != nil || ip.Zone() != "") && (d.low == "" || !dhcpListenTags.MatchString(addr)) {
			return fmt.Errorf("invalid DHCP listen address: %v: dnsmasq needs an IP address", addr)
		}
		if ip, err := netip.ParseAddr(dhcpRangeStart(d.low)); d.netmask != "" && err == nil && ip.Is6() {
			return fmt.Errorf("DHCP on %v has an IPv4 netmask and the IPv6 range %v to %v", addr, d.low, d.high)
		}
	}

	return nil
}

// Commit completes the changes to the Minirouter configuration file
func (r *Router) Commit(ns *Namespace) error {
	log.Debugln("Commit")

	if err := r.checkDHCP(); err != nil {
		return err
	}
	if err := r.checkBGP(); err != nil {
		return err
	}

	filename := fmt.Sprintf("minirouter-%v", r.vm.GetName())

	// HAX: the default namespace doesn't get a subdir so we should drop the
	// minirouter conf in f_iomBase
	path := *f_iomBase
	if namespace := r.vm.GetNamespace(); namespace != DefaultNamespace {
		path = filepath.Join(*f_iomBase, namespace)
	}

	// the namespace folder may not exist yet
	if err := os.MkdirAll(path, 0775); err != nil {
		return err
	}

	prefix := fmt.Sprintf("minirouter-%v", r.vm.GetName())

	// this commit replaces the last one, so it must flush the IPs too
	if r.ipsPending(ns.ccServer, prefix) {
		r.updateIPs = true
	}

	if err := r.writeConfigFile(filepath.Join(path, filename)); err != nil {
		return err
	}

	// remove any previous commands
	if err := ns.ccServer.DeleteCommands(prefix); err != nil {
		if !strings.HasPrefix(err.Error(), "no such prefix") {
			return err
		}
	}

	filter := &ron.Filter{
		UUID: r.vm.GetUUID(),
	}

	// issue cc commands for this router
	cmd := &ron.Command{
		Command: []string{"rm", filepath.Join("/tmp/miniccc/files", prefix)},
		Prefix:  prefix,
		Filter:  filter,
	}
	ns.ccServer.NewCommand(cmd)

	cmd = &ron.Command{
		Prefix: prefix,
		Filter: filter,
	}
	cmd.FilesSend = append(cmd.FilesSend, prefix)
	ns.ccServer.NewCommand(cmd)

	cmd = &ron.Command{
		Command: []string{"minirouter", "-u", filepath.Join("/tmp/miniccc/files", prefix)},
		Prefix:  prefix,
		Filter:  filter,
	}
	id := ns.ccServer.NewCommand(cmd)

	r.ipsCommand = 0
	if r.updateIPs {
		r.ipsCommand = id
	}
	r.updateIPs = false // IPs are no longer stale

	return nil
}

// Sets log level for Minirouter
func (r *Router) LogLevel(level string) {
	log.Debug("RouterLogLevel: %v", level)

	r.logLevel = level
}

// Adds an ip address to the specified interface. This could be ethernet or Loopback
func (r *Router) InterfaceAdd(n int, i string, loopback bool) error {
	log.Debug("RouterInterfaceAdd: %v, %v", n, i)
	if loopback {
		if i == "dhcp" {
			return fmt.Errorf("Cannot put %v on loopback", i)
		}
		if !routerIsValidIP(i) {
			return fmt.Errorf("invalid IP: %v", i)
		}
		if r.routerIPExistance(n, i, loopback) {
			return fmt.Errorf("IP %v already exists", i)
		}
		if ip, ok := r.Loopbacks[n]; ok {
			return fmt.Errorf("loopback index %v already has address %v", n, ip)
		}
		log.Debug("adding Loopback ip %v", i)
		r.Loopbacks[n] = i
		r.updateIPs = true
		return nil
	}
	if n < 0 || n >= len(r.IPs) {
		return fmt.Errorf("no such network index: %v", n)
	}
	if !routerIsValidIP(i) {
		return fmt.Errorf("invalid IP: %v", i)
	}
	if r.routerIPExistance(n, i, loopback) {
		return fmt.Errorf("IP %v already exists", i)
	}
	log.Debug("adding ip %v", i)
	r.IPs[n] = append(r.IPs[n], i)
	r.updateIPs = true

	return nil
}

// Removes ip(s) from interface or loopback
func (r *Router) InterfaceDel(n string, i string, lo bool) error {
	log.Debug("RouterInterfaceDel: %v, %v", n, i)

	if n == "" {
		// delete all interfaces on all networks
		r.IPs = make([][]string, len(r.IPs))
		r.Loopbacks = make(map[int]string)
		r.updateIPs = true
		return nil
	}

	network, err := strconv.Atoi(n)
	if err != nil {
		return err
	}

	// check if request is to delete all loopbacks or just specific loopback
	if lo {
		if i == "all" {
			r.Loopbacks = make(map[int]string)
			r.updateIPs = true
			return nil
		}
		if ip, ok := r.Loopbacks[network]; !ok || ip != i {
			return fmt.Errorf("no such network: %v", i)
		}
		delete(r.Loopbacks, network)
		r.updateIPs = true
		return nil
	}

	if network < 0 || network >= len(r.IPs) {
		return fmt.Errorf("no such network index: %v", network)
	}

	if i == "" || i == "all" {
		r.IPs[network] = []string{}
		r.updateIPs = true
		return nil
	}

	if !routerIsValidIP(i) {
		return fmt.Errorf("invalid IP: %v", i)
	}

	var found bool
	for j, v := range r.IPs[network] {
		if i == v {
			log.Debug("removing ip %v", i)
			r.IPs[network] = append(r.IPs[network][:j], r.IPs[network][j+1:]...)
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("no such network: %v", i)
	}
	r.updateIPs = true

	return nil
}

// Checks if the IP is valid
func routerIsValidIP(i string) bool {
	if _, _, err := net.ParseCIDR(i); err != nil && i != "dhcp" {
		return false
	}
	return true
}

// Checks if the IP Currently Exists
func (r *Router) routerIPExistance(n int, i string, loopback bool) bool {
	if loopback {
		for _, v := range r.Loopbacks {
			if v == i {
				return true
			}
		}
	} else {
		for _, v := range r.IPs[n] {
			if v == i {
				return true
			}
		}
	}
	return false
}

// Returns the router ID based on established rules
// Manually configure has highest preference -> Highest loopback -> Highest interface
// The result is not stored, so it follows later address changes. BIRD needs
// an IPv4 router ID, so IPv6 addresses are never picked.
func (r *Router) setRouterID() string {
	if strings.Compare(r.routerID, "0.0.0.0") != 0 {
		return r.routerID
	}
	id := r.routerID
	higher := func(ip string) bool {
		p := net.ParseIP(strings.Split(ip, "/")[0])
		return p.To4() != nil && bytes.Compare(p, net.ParseIP(id)) == 1
	}
	for _, ip := range r.Loopbacks {
		log.Debug("compare loopback ip %v with current router id %v", ip, id)
		if higher(ip) {
			log.Debug("found new router id %v", ip)
			id = net.ParseIP(strings.Split(ip, "/")[0]).To4().String()
		}
	}
	if id != r.routerID {
		return id
	}
	for _, iplist := range r.IPs {
		for _, ip := range iplist {
			log.Debug("compare int ip %v with current router id %v", ip, id)
			if higher(ip) {
				log.Debug("found new router id %v", ip)
				id = net.ParseIP(strings.Split(ip, "/")[0]).To4().String()
			}
		}
	}
	return id
}

// dhcpRangeStart returns the address in low, which can follow other
// comma-separated dnsmasq fields.
func dhcpRangeStart(low string) string {
	return low[strings.LastIndex(low, ",")+1:]
}

// Sets DHCP Range
func (r *Router) DHCPAddRange(addr, low, high string) error {
	first := dhcpRangeStart(low)
	// more fields can also follow high
	last, _, _ := strings.Cut(high, ",")
	l, err := netip.ParseAddr(first)
	if err != nil || l.Zone() != "" {
		return fmt.Errorf("invalid DHCP range: %v is not an address", first)
	}
	h, err := netip.ParseAddr(last)
	if err == nil && h.Zone() == "" {
		if l.Is4() != h.Is4() {
			return fmt.Errorf("DHCP range %v to %v must be all IPv4 or all IPv6", low, high)
		}
	} else if !isDHCPRangeMode(last, l) {
		return fmt.Errorf("invalid DHCP range: %v is not an address or a dnsmasq mode", last)
	}

	d := r.dhcpFindOrCreate(addr)

	d.low = low
	d.high = high

	return nil
}

// Turns on DHCP Function to the router
func (r *Router) DHCPAddRouter(addr, rtr string) error {
	if !isIPv4List(rtr) {
		return fmt.Errorf("invalid router address: %v, want IPv4", rtr)
	}

	d := r.dhcpFindOrCreate(addr)

	d.router = rtr

	return nil
}

// Adds DNS server information to the router for DHCP
func (r *Router) DHCPAddDNS(addr, dns string) error {
	if !isIPv4List(dns) {
		return fmt.Errorf("invalid DNS server address: %v, want IPv4", dns)
	}

	d := r.dhcpFindOrCreate(addr)

	d.dns = dns

	return nil
}

// Sets the netmask handed out for a DHCP range, needed for relayed subnets
func (r *Router) DHCPAddNetmask(addr, mask string) error {
	if listen := net.ParseIP(addr); listen.To4() == nil || mappedIPv4(addr, listen) {
		return fmt.Errorf("invalid listen address: %v: netmask needs an IPv4 address", addr)
	}
	ip := net.ParseIP(mask).To4()
	if ip == nil {
		return fmt.Errorf("invalid netmask: %v", mask)
	}
	if ones, bits := net.IPMask(ip).Size(); ones == 0 && bits == 0 {
		return fmt.Errorf("invalid netmask: %v", mask)
	}

	d := r.dhcpFindOrCreate(addr)

	d.netmask = ip.String()

	return nil
}

// Relays DHCP requests arriving on addr to a DHCP server
func (r *Router) DHCPAddRelay(addr, server string) error {
	listen, srv := net.ParseIP(addr), net.ParseIP(server)
	if listen == nil || mappedIPv4(addr, listen) {
		return fmt.Errorf("invalid listen address: %v", addr)
	}
	if srv == nil {
		return fmt.Errorf("invalid DHCP server address: %v", server)
	}
	// dnsmasq relays to these servers only through a named interface
	if srv.IsMulticast() || srv.IsUnspecified() || srv.Equal(net.IPv4bcast) ||
		(srv.To4() == nil && srv.IsLinkLocalUnicast()) {
		return fmt.Errorf("DHCP server address must be a unicast address that is not IPv6 link-local: %v", server)
	}
	// dnsmasq cannot relay DHCPv4 to a DHCPv6 server or vice versa
	if (listen.To4() == nil) != (srv.To4() == nil) {
		return fmt.Errorf("listen address %v and DHCP server %v must both be IPv4 or both be IPv6", addr, server)
	}
	server = srv.String()

	d := r.dhcpFindOrCreate(addr)

	for _, s := range d.relay {
		if s == server {
			return nil
		}
	}
	d.relay = append(d.relay, server)

	return nil
}

// Removes one relay server, or all of them when server is empty
func (r *Router) DHCPDelRelay(addr, server string) error {
	d, ok := r.dhcp[addr]
	if !ok {
		return fmt.Errorf("no such address: %v", addr)
	}

	if server == "" {
		d.relay = nil
		return nil
	}
	if ip := net.ParseIP(server); ip != nil {
		server = ip.String()
	}

	for i, s := range d.relay {
		if s == server {
			d.relay = append(d.relay[:i], d.relay[i+1:]...)
			return nil
		}
	}

	return fmt.Errorf("no such relay server: %v", server)
}

var (
	// dhcpHostField matches a field that dnsmasq accepts in a dhcp-host line,
	// such as a MAC address, client ID, tag, IPv4 address, or host name.
	dhcpHostField = regexp.MustCompile(`^(([Ii][Dd]:)?([0-9A-Fa-f]*-)?(\*|[0-9A-Fa-f]*)(:(\*|[0-9A-Fa-f]*))+` +
		`|[Ii][Dd]:[^:]*|(set|net|tag):.*|[0-9]*\.[0-9.]*/[0-9]+|\.*[0-9A-Za-z][0-9A-Za-z._-]*|)$`)

	// dhcpLongLabel matches a word with a label that is too long for a host name.
	dhcpLongLabel = regexp.MustCompile(`^[^:]*[^:.]{64}[^:]*$`)
)

// isDHCPHost6 reports if dnsmasq accepts s in the brackets of a dhcp-host line:
// an IPv6 address with an optional prefix length.
func isDHCPHost6(s string) bool {
	addr, bits, _ := strings.Cut(s, "/")
	ip := net.ParseIP(addr)
	if ip == nil || isIPv4(addr) || strings.Trim(bits, "0123456789") != "" {
		return false
	}
	if bits == "" {
		return true
	}

	n, err := strconv.Atoi(bits)
	if err != nil || n > 128 {
		return false
	}

	// dnsmasq checks only the last 64 bits of the address: a prefix length of 32
	// needs the last 32 bits to be 0, and 0, 64, and 128 accept any address
	past := uint64(1)<<((128-n)%64) - 1
	return binary.BigEndian.Uint64(ip[8:])&past == 0
}

// isDHCPHost reports if dnsmasq accepts s, one or more comma-separated fields,
// in a dhcp-host line.
func isDHCPHost(s string) bool {
	for _, f := range strings.Split(s, ",") {
		if strings.HasPrefix(f, "[") && strings.HasSuffix(f, "]") {
			if !isDHCPHost6(f[1 : len(f)-1]) {
				return false
			}
		} else if !dhcpHostField.MatchString(f) || dhcpLongLabel.MatchString(f) {
			return false
		}
	}

	return true
}

// Creates a static IP reseravtion for DHCP
func (r *Router) DHCPAddStatic(addr, mac, ip string) error {
	if !isDHCPHost(mac) {
		return fmt.Errorf("invalid MAC address: %v", mac)
	}
	if !isDHCPHost(ip) {
		return fmt.Errorf("invalid static DHCP address: %v", ip)
	}

	d := r.dhcpFindOrCreate(addr)

	d.static[mac] = ip

	return nil
}

func isIPv4(s string) bool {
	ip, err := netip.ParseAddr(s)
	return err == nil && ip.Is4()
}

var (
	// dhcpRangeModes6 matches the modes that dnsmasq accepts after the first
	// address of an IPv6 range.
	dhcpRangeModes6 = regexp.MustCompile(`^(static|ra-only|ra-names|ra-stateless|ra-advrouter|slaac|off-link)$`)

	// dhcpRangeLast6 matches the prefix length and the lease time, which must
	// come after the modes.
	dhcpRangeLast6 = regexp.MustCompile(`^(deprecated|infinite|[0-9]+[smhdw]?)$`)
)

// isDHCPRangeMode reports if s can follow first, the first address of a DHCP
// range, in place of the last address.
func isDHCPRangeMode(s string, first netip.Addr) bool {
	if first.Is4() {
		return s == "static" || s == "proxy"
	}

	return isRAMode(s, first) || dhcpRangeLast6.MatchString(s)
}

// isRAMode reports if s can follow first, the first address of an IPv6 range,
// and come before other modes.
func isRAMode(s string, first netip.Addr) bool {
	if strings.HasPrefix(s, "constructor:") {
		// the prefix comes from the interface
		return strings.HasPrefix(first.String(), "::")
	}

	return dhcpRangeModes6.MatchString(s)
}

// isIPv4List reports if dnsmasq accepts s as the addresses of a DHCPv4 option:
// comma-separated IPv4 addresses. It ignores a prefix length.
func isIPv4List(s string) bool {
	for _, v := range strings.Split(s, ",") {
		ip, bits, _ := strings.Cut(v, "/")
		if !isIPv4(ip) || strings.Trim(bits, "0123456789") != "" {
			return false
		}
	}

	return true
}

// mappedIPv4 reports if s writes the IPv4 address ip in IPv6 form, such as
// ::ffff:10.0.0.1. dnsmasq does not accept this form for an IPv4 address.
func mappedIPv4(s string, ip net.IP) bool {
	return ip.To4() != nil && strings.Contains(s, ":")
}

func (r *Router) dhcpFindOrCreate(addr string) *dhcp {
	if d, ok := r.dhcp[addr]; ok {
		return d
	}
	d := &dhcp{
		addr:   addr,
		static: make(map[string]string),
	}
	r.dhcp[addr] = d
	return d
}

// toString for DHCP object
func (d *dhcp) String() string {
	var o bytes.Buffer

	w := new(tabwriter.Writer)
	w.Init(&o, 5, 0, 1, ' ', 0)

	fmt.Fprintf(w, "Listen address:\t%v\n", d.addr)
	fmt.Fprintf(w, "Low address:\t%v\n", d.low)
	fmt.Fprintf(w, "High address:\t%v\n", d.high)
	if d.netmask != "" {
		fmt.Fprintf(w, "Netmask:\t%v\n", d.netmask)
	}
	if len(d.relay) > 0 {
		fmt.Fprintf(w, "Relay to:\t%v\n", strings.Join(d.relay, ", "))
	}
	fmt.Fprintf(w, "Router:\t%v\n", d.router)
	fmt.Fprintf(w, "DNS:\t%v\n", d.dns)
	fmt.Fprintf(w, "Static IPs:\t\n")
	w.Flush()

	w = new(tabwriter.Writer)
	w.Init(&o, 5, 0, 1, ' ', 0)

	var keys []string
	for k := range d.static {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, mac := range keys {
		ip := d.static[mac]
		fmt.Fprintf(w, "\t%v\t%v\n", mac, ip)
	}
	w.Flush()

	return o.String()
}

func (r *Router) DNSAdd(ip, hostname string) {
	r.dns[ip] = append(r.dns[ip], hostname)
}

func (r *Router) DNSDel(ip string) error {
	if ip == "" {
		r.dns = make(map[string][]string)
	} else if _, ok := r.dns[ip]; ok {
		delete(r.dns, ip)
	} else {
		return fmt.Errorf("no such ip: %v", ip)
	}
	return nil
}

// hostNameRegexp matches a string that has only the characters of a host name
var hostNameRegexp = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// isServerName reports if s can be a host name. When s has only digits and dots,
// it must be an IPv4 address in a form that dnsmasq resolves, such as 10.1.
func isServerName(s string) bool {
	if strings.Trim(s, "0123456789.") != "" {
		return hostNameRegexp.MatchString(s)
	}

	parts := strings.Split(s, ".")
	if len(parts) > 4 {
		return false
	}
	for i, p := range parts {
		bits := 8
		if i == len(parts)-1 {
			bits = 8 * (4 - i) // the last part covers the remaining bytes
		}
		// a part that starts with 0 is octal
		if _, err := strconv.ParseUint(p, 0, bits); err != nil {
			return false
		}
	}

	return true
}

// Upstream takes an IP address or a host name, /domain/server, or /domain/ for
// no server. dnsmasq rejects its whole config if a host name does not resolve.
func (r *Router) Upstream(server string) error {
	addr := server
	if strings.HasPrefix(server, "/") {
		i := strings.LastIndex(server, "/")
		if i == 0 {
			// dnsmasq reads /x as the server x, not as a domain
			return fmt.Errorf("invalid upstream server: %v", server)
		}
		addr = server[i+1:]
	}

	if addr != "" {
		host, _, _ := strings.Cut(addr, "@") // the interface to use
		if _, err := netip.ParseAddr(host); err != nil && !isServerName(host) {
			return fmt.Errorf("invalid upstream server: %v", server)
		}
	}

	r.upstream = server

	return nil
}

func (r *Router) UpstreamDel() error {
	r.upstream = ""

	return nil
}

// DnsmasqAdd appends a raw line to the router's dnsmasq config, ignoring
// exact duplicates.
func (r *Router) DnsmasqAdd(line string) error {
	if strings.ContainsAny(line, "\r\n\x00") {
		return errors.New("dnsmasq config line must be a single line")
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return errors.New("empty dnsmasq config line")
	}
	// minirouter reads commands with a bufio.Scanner, which drops longer lines
	if n := len(dnsmasqCustomCmd(line)); n >= bufio.MaxScanTokenSize {
		return fmt.Errorf("dnsmasq config line too long: %v bytes encoded, limit is %v", n, bufio.MaxScanTokenSize-1)
	}

	for _, v := range r.dnsmasq {
		if v == line {
			return nil
		}
	}

	r.dnsmasq = append(r.dnsmasq, line)
	return nil
}

// DnsmasqDel removes a raw dnsmasq config line, or all of them if line is
// empty.
func (r *Router) DnsmasqDel(line string) error {
	line = strings.TrimSpace(line)
	if line == "" {
		r.dnsmasq = nil
		return nil
	}

	for i, v := range r.dnsmasq {
		if v == line {
			r.dnsmasq = append(r.dnsmasq[:i], r.dnsmasq[i+1:]...)
			return nil
		}
	}

	return fmt.Errorf("no such dnsmasq config line: %v", line)
}

// dnsmasqCustomCmd returns the minirouter command, with its newline, that adds
// line to the guest's dnsmasq config.
func dnsmasqCustomCmd(line string) string {
	return "dnsmasq custom " + quoteMinicli(line) + "\n"
}

// quoteMinicli double-quotes s so minirouter's minicli parses it back as a
// single argument, including spaces, quotes, and comment leaders.
func quoteMinicli(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func (r *Router) Gateway(gw string) error {
	if ip, err := netip.ParseAddr(gw); err == nil && ip.Is6() && ip.IsLinkLocalUnicast() {
		return fmt.Errorf("invalid gateway: %v, IPv6 link-local addresses are not supported", gw)
	}

	r.gw = gw

	return nil
}

func (r *Router) GatewayDel() error {
	r.gw = ""

	return nil
}

func (r *Router) RADAdd(subnet string) error {
	// more dnsmasq fields can follow a comma
	fields := strings.Split(subnet, ",")
	first, err := netip.ParseAddr(fields[0])
	if err != nil || first.Is4() || first.Zone() != "" {
		return fmt.Errorf("invalid subnet: %v, want an IPv6 subnet without a prefix length", subnet)
	}

	for i, f := range fields[1:] {
		// a last address makes a DHCPv6 range
		last, err := netip.ParseAddr(f)
		if i == 0 && err == nil && netip.PrefixFrom(first, 64).Contains(last) {
			continue
		}

		// the guest adds the mode ra-names at the end
		if !isRAMode(f, first) {
			return fmt.Errorf("invalid subnet: %v: %q is not a dnsmasq RA mode", subnet, f)
		}
	}

	r.rad[subnet] = true

	return nil
}

func (r *Router) RADDel(subnet string) error {
	if subnet == "" {
		r.rad = make(map[string]bool)
	} else {
		if _, ok := r.rad[subnet]; ok {
			delete(r.rad, subnet)
		} else {
			return fmt.Errorf("no such subnet: %v", subnet)
		}
	}
	return nil
}

// birdName matches a name with only the characters that BIRD accepts.
var birdName = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

// checkBirdName returns an error for a name that would make BIRD reject its
// whole config. kind is what the name is for, and max is its maximum length.
func checkBirdName(kind, name string, max int) error {
	if len(name) > max || !birdName.MatchString(name) {
		return fmt.Errorf("invalid %v name: %q: BIRD accepts letters, digits, and _ . : -, and at most %v characters", kind, name, max)
	}

	return nil
}

// checkStaticRoute returns an error for a network or a next hop that the guest
// would drop, or that would make BIRD reject its whole config.
func checkStaticRoute(network, nh string) error {
	if p, err := netip.ParsePrefix(network); err != nil || p != p.Masked() {
		return fmt.Errorf("invalid network: %v, want a network address such as 12.0.0.0/24", network)
	}
	v6 := strings.Contains(network, ":")

	if nh == "0" || nh == "null" {
		// an older minirouter puts a reject route only in the IPv4 bird config
		if v6 {
			return fmt.Errorf("an IPv6 route needs a next hop: %v", network)
		}
		return nil
	}

	ip, err := netip.ParseAddr(nh)
	if err != nil || ip.Zone() != "" || ip.Is4In6() {
		return fmt.Errorf("invalid next hop: %v, want an IP address, or 0 to reject the traffic", nh)
	}
	if ip.Is6() != v6 {
		return fmt.Errorf("invalid next hop: %v, want the IP version of %v", nh, network)
	}

	return nil
}

// Adds a static routes for the router
// These can be standard routes or named routes that can referenced by Bird
func (r *Router) RouteStaticAdd(network, nh, name string) error {
	if err := checkStaticRoute(network, nh); err != nil {
		return err
	}

	if name != "" {
		// BIRD accepts 64 characters, and the guest adds "static_"
		if err := checkBirdName("route", name, 57); err != nil {
			return err
		}
		if r.namedRoutes[name] == nil {
			r.namedRoutes[name] = make(map[string]string)
		}
		if nh == "0" {
			nh = ""
		}
		r.namedRoutes[name][network] = nh
	} else {
		r.staticRoutes[network] = nh
	}

	return nil
}

// Removes static route(s) for the router
func (r *Router) RouteStaticDel(network string) error {
	if network == "" || network == "all" {
		r.staticRoutes = make(map[string]string)
		return nil
	}

	if _, ok := r.staticRoutes[network]; !ok {
		return fmt.Errorf("no such static route: %v", network)
	}
	delete(r.staticRoutes, network)
	return nil
}

// Removes named route(s) for the router
func (r *Router) NamedRouteStaticDel(network, name string) error {
	if name == "" {
		r.namedRoutes = make(map[string]map[string]string)
		return nil
	}

	if _, ok := r.namedRoutes[name]; !ok {
		return fmt.Errorf("no such named static route: %v", name)
	}

	if network == "all" {
		delete(r.namedRoutes, name)
		return nil
	}

	if _, ok := r.namedRoutes[name][network]; !ok {
		return fmt.Errorf("no such network in named static route: %v", network)
	}

	delete(r.namedRoutes[name], network)
	return nil
}

// Sets up or returns existing OSPF Area
func (r *Router) ospfFindOrCreate(area string) *ospf {
	if o, ok := r.ospfRoutes[area]; ok {
		return o
	}
	o := &ospf{
		area:       area,
		interfaces: make(map[string]map[string]string),
		prefixes:   make(map[string]bool),
	}
	r.ospfRoutes[area] = o
	return o
}

// toString for OSPF objects
func (o *ospf) String() string {
	var out bytes.Buffer

	fmt.Fprintf(&out, "OSPF Area:\t%v\n", o.area)
	fmt.Fprintf(&out, "Interfaces:\n")

	var keys []string
	for k := range o.interfaces {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, iface := range keys {
		fmt.Fprintf(&out, "\t%v\n", iface)
	}

	if len(o.prefixes) > 0 {
		fmt.Fprintln(&out, "OSPF Export Networks or Routes:")

		keys = nil
		for k := range o.prefixes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, filter := range keys {
			fmt.Fprintf(&out, "\t%v\n", filter)
		}
	}

	return out.String()
}

// Adds interface,network and/or filter information for OSPF
func (r *Router) RouteOSPFAdd(area, iface, filter string) error {
	if iface != "" && iface != "lo" {
		n, err := strconv.Atoi(iface)
		if err != nil {
			return fmt.Errorf("invalid network: %v : %v", iface, err)
		}
		if n < 0 || n >= len(r.IPs) {
			return fmt.Errorf("no such network index: %v", n)
		}
	}

	o := r.ospfFindOrCreate(area)
	if _, ok := o.interfaces[iface]; iface != "" && !ok {
		o.interfaces[iface] = make(map[string]string)
	}
	if filter != "" {
		if strings.Contains(filter, "/") {
			o.prefixes[filter] = false
		} else {
			o.prefixes[filter] = true
		}
	}

	return nil
}

func (r *Router) RouteOSPFOption(area, iface, option, value string) {
	o := r.ospfFindOrCreate(area)
	if _, ok := o.interfaces[iface]; !ok {
		o.interfaces[iface] = make(map[string]string)
	}

	o.interfaces[iface][option] = value
}

// Deletes an OSPF Interface Setting or the entire area
func (r *Router) RouteOSPFDel(area, iface string) error {
	if area == "" {
		r.ospfRoutes = make(map[string]*ospf)
		return nil
	}
	o, ok := r.ospfRoutes[area]
	if !ok {
		return fmt.Errorf("no such area: %v", area)
	}

	if iface == "" {
		o.interfaces = make(map[string]map[string]string)
		return nil
	}
	if _, ok := o.interfaces[iface]; ok {
		delete(o.interfaces, iface)
		return nil
	}
	return fmt.Errorf("no such interface: %v", iface)
}

// Deletes a specific network or filter from OSPF
func (r *Router) RouteOSPFDelFilter(area, filter string) error {
	if area == "" {
		r.ospfRoutes = make(map[string]*ospf)
		return nil
	}

	o, ok := r.ospfRoutes[area]
	if !ok {
		return fmt.Errorf("no such area: %v", area)
	}

	if filter == "" {
		o.prefixes = make(map[string]bool)
		return nil
	}

	if _, ok := o.prefixes[filter]; ok {
		delete(o.prefixes, filter)
		return nil
	}

	return fmt.Errorf("no such filter: %v", filter)
}

// Sets up or returns existing BGP Process
func (r *Router) bgpFindOrCreate(bgpprocess string) *bgp {
	log.Debugln("Finding or creating Bgp process")
	if b, ok := r.bgpRoutes[bgpprocess]; ok {
		log.Debug("found bgp %v", b.processName)
		return b
	}
	b := &bgp{
		processName:    bgpprocess,
		exportNetworks: make(map[string]bool),
	}
	log.Debug("created bgp %v", b.processName)
	r.bgpRoutes[bgpprocess] = b
	return b
}

// Adds BGP configuration information
func (r *Router) RouteBGPAdd(islocal bool, processname string, ip string, as int) {
	b := r.bgpFindOrCreate(processname)
	if islocal {
		log.Debugln("Setting local IP and AS bgp")
		b.localIP = ip
		b.localAS = as
	} else {
		log.Debugln("Setting neighbor IP and AS bgp")
		b.neighborIP = ip
		b.neighborAs = as
	}
}

// Adds BGP export rules
func (r *Router) ExportBGP(processname string, all bool, filter string) {
	b := r.bgpFindOrCreate(processname)
	log.Debugln("Setting export")
	if all {
		b.exportNetworks["all"] = true
	} else {
		b.exportNetworks[filter] = true
		//r.RouteStaticAdd(network, "", processname)
	}
}

// Resets BGP route reflector status
func (r *Router) RouteBGPRRDel(processname string) error {
	if _, ok := r.bgpRoutes[processname]; !ok {
		return fmt.Errorf("no such bgp process: %v", processname)
	}
	r.bgpRoutes[processname].routeReflector = false
	return nil
}

// Resets certain BGP settings or deletes the entire bgp process
func (r *Router) RouteBGPDel(processname string, local, clearall bool) error {
	if _, ok := r.bgpRoutes[processname]; !ok && processname != "" {
		return fmt.Errorf("no such bgp process: %v", processname)
	}
	if processname == "" {
		r.bgpRoutes = make(map[string]*bgp)
		return nil
	}
	if !clearall {
		if local {
			r.bgpRoutes[processname].localIP = ""
			r.bgpRoutes[processname].localAS = 0
			return nil
		} else {
			r.bgpRoutes[processname].neighborIP = ""
			r.bgpRoutes[processname].neighborAs = 0
			return nil
		}
	}
	delete(r.bgpRoutes, processname)
	return nil
}

func (r *Router) FirewallDefault(d string) error {
	log.Debug("RouterFirewallDefault: %s", d)

	r.fw.defaultAction = d
	return nil
}

func (r *Router) FirewallAdd(n int, in bool, src, dst, proto, action string) error {
	log.Debug("RouterFirewallAdd: %d, %v, %s, %s, %s, %s", n, in, src, dst, proto, action)

	if n < 0 || n >= len(r.fw.rules) {
		return fmt.Errorf("no such network index: %v", n)
	}

	rule := &fwRule{in: in, src: src, dst: dst, proto: proto, action: action}
	r.fw.rules[n] = append(r.fw.rules[n], rule)

	return nil
}

func (r *Router) FirewallChainDefault(chain, d string) error {
	log.Debug("RouterFirewallChainDefault: %s, %s", chain, d)

	c, ok := r.fw.chains[chain]
	if !ok {
		c = new(fwChain)
		r.fw.chains[chain] = c
	}

	c.defaultAction = d
	return nil
}

func (r *Router) FirewallChainAdd(chain, src, dst, proto, action string) error {
	log.Debug("RouterFirewallChainAdd: %s, %s, %s, %s, %s", chain, src, dst, proto, action)

	c, ok := r.fw.chains[chain]
	if !ok {
		c = &fwChain{defaultAction: "drop"}
		r.fw.chains[chain] = c
	}

	rule := &fwRule{src: src, dst: dst, proto: proto, action: action}
	c.rules = append(c.rules, rule)

	return nil
}

func (r *Router) FirewallChainApply(n int, in bool, chain string) error {
	log.Debug("RouterFirewallChainApply: %d, %v, %s", n, in, chain)

	if _, ok := r.fw.chains[chain]; !ok {
		return fmt.Errorf("unknown chain %s", chain)
	}

	if n < 0 || n >= len(r.fw.rules) {
		return fmt.Errorf("no such network index: %v", n)
	}

	rule := &fwRule{in: in, action: chain}
	r.fw.rules[n] = append(r.fw.rules[n], rule)

	return nil
}

func (r *Router) FirewallFlush() error {
	log.Debug("RouterFirewallFlush")

	i := len(r.fw.rules)
	r.fw = &fw{
		defaultAction: "accept",
		rules:         make([][]*fwRule, i),
		chains:        make(map[string]*fwChain),
	}

	return nil
}

// toString for BGP Object
func (b *bgp) String() string {
	var out bytes.Buffer
	fmt.Fprintf(&out, "BGP Process Name:\t%v\n", b.processName)
	fmt.Fprintf(&out, "BGP Local IP:\t%v\n", b.localIP)
	fmt.Fprintf(&out, "BGP Local As:\t%v\n", b.localAS)
	fmt.Fprintf(&out, "BGP Neighbor IP:\t%v\n", b.neighborIP)
	fmt.Fprintf(&out, "BGP Neighbor As:\t%v\n", b.neighborAs)
	fmt.Fprintf(&out, "BGP RouteReflector:\t%v\n", b.routeReflector)
	if len(b.exportNetworks) > 0 {
		fmt.Fprintln(&out, "BGP Export Networks or Routes:")

		var keys []string
		for k := range b.exportNetworks {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, filter := range keys {
			fmt.Fprintf(&out, "\t%v\n", filter)
		}
	}
	return out.String()
}
