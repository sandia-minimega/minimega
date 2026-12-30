package main

import (
	"maps"
	"math/rand"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

var (
	BIRD_CONFIG  = "/etc/bird.conf"
	BIRD6_CONFIG = "/etc/bird6.conf"
)

// birdName matches a static route name that BIRD accepts: the protocol name is
// "static_" plus the name, and has at most 64 characters.
var birdName = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,57}$`)

type Bird struct {
	Static       map[string]string
	NamedStatic  map[string]map[string]string
	Static6      map[string]string
	NamedStatic6 map[string]map[string]string
	OSPF         map[string]*OSPF
	BGP          map[string]*BGP
	RouterID     string
	ExportOSPF   bool
	IPv6         bool // the config is for bird6
}

var (
	birdData    *Bird
	birdDaemon  *daemon
	bird6Daemon *daemon
	birdID      string
)

type OSPF struct {
	Area           string
	Interfaces     map[string]map[string]string
	Prefixes       map[string]bool
	Filternetworks map[string]bool
}

type BGP struct {
	ProcessName       string
	LocalIP           string
	LocalAS           int
	NeighborIP        string
	NeighborAS        int
	RouteReflector    bool
	ExportNetworks    map[string]bool
	AdvertiseInternal bool
}

func init() {
	minicli.Register(&minicli.Handler{
		Patterns: []string{
			"bird <flush,>",
			"bird <commit,>",
			"bird <routerid,> <id>",
			"bird <static,> <network> <nh> <name>",
			"bird <ospf,> <area> <network or lo>",
			"bird <ospf,> <area> <network or lo> <option> <value>",
			"bird <ospf,> <area> <filter,> <filtername or IPv4/MASK>",
			"bird <bgp,> <processname> <local,neighbor> <IPv4> <asnumber>",
			"bird <bgp,> <processname> <rrclient,>",
			"bird <bgp,> <processname> <filter,> <filtername>",
		},
		Call: handleBird,
	})
	birdID = getRouterID()
	birdData = &Bird{
		Static:       make(map[string]string),
		NamedStatic:  make(map[string]map[string]string),
		Static6:      make(map[string]string),
		NamedStatic6: make(map[string]map[string]string),
		OSPF:         make(map[string]*OSPF),
		BGP:          make(map[string]*BGP),
		RouterID:     birdID,
		ExportOSPF:   false,
	}

}
func handleBird(c *minicli.Command, r chan<- minicli.Responses) {
	defer func() {
		r <- nil
	}()
	log.Debugln("bird: Parsing command")
	if c.BoolArgs["flush"] {
		birdData = &Bird{
			Static:       make(map[string]string),
			NamedStatic:  make(map[string]map[string]string),
			Static6:      make(map[string]string),
			NamedStatic6: make(map[string]map[string]string),
			OSPF:         make(map[string]*OSPF),
			BGP:          make(map[string]*BGP),
			RouterID:     birdID,
		}
	} else if c.BoolArgs["commit"] {
		birdConfig()
		birdRestart()
	} else if c.BoolArgs["static"] {
		name := c.StringArgs["name"]
		network := c.StringArgs["network"]
		nh := c.StringArgs["nh"]
		if nh == "null" {
			nh = ""
		}

		// BIRD rejects its whole config for one bad route
		ipv6 := strings.Contains(network, ":")
		switch {
		case !birdName.MatchString(name):
			log.Error("static route %v: BIRD does not accept the name %v", network, name)
			return
		case nh != "" && !isIPv4(nh) && !isIPv6(nh):
			log.Error("static route %v: the next hop %v is not an IP address", network, nh)
			return
		case nh != "" && strings.Contains(nh, ":") != ipv6:
			log.Error("static route %v: the next hop %v has the other IP version", network, nh)
			return
		}

		static, named := birdData.Static, birdData.NamedStatic
		if ipv6 {
			static, named = birdData.Static6, birdData.NamedStatic6
		}
		if name == "null" && nh != "" {
			static[network] = nh
		} else {
			if named[name] == nil {
				named[name] = make(map[string]string)
			}
			named[name][network] = nh
		}
	} else if c.BoolArgs["ospf"] {
		area := c.StringArgs["area"]
		if c.BoolArgs["filter"] {
			o := OSPFFindOrCreate(area)
			birdData.ExportOSPF = true
			if strings.Contains(c.StringArgs["filtername"], "/") {
				o.Prefixes[c.StringArgs["filtername"]] = true
			} else {
				o.Filternetworks[c.StringArgs["filtername"]] = true
			}
		} else {
			network := c.StringArgs["network"]
			var iface string
			if network == "lo" {
				iface = "lo"
			} else {
				var idx int
				var err error
				// get an interface from the index
				idx, err = strconv.Atoi(network)
				if err != nil {
					log.Errorln(err)
					return
				}

				iface, err = findEth(idx)
				if err != nil {
					log.Errorln(err)
					return
				}
			}

			o := OSPFFindOrCreate(area)
			if _, ok := o.Interfaces[iface]; !ok {
				o.Interfaces[iface] = make(map[string]string)
			}

			// set options, if any
			if opt := c.StringArgs["option"]; opt != "" {
				o.Interfaces[iface][opt] = c.StringArgs["value"]
			}
		}
	} else if c.BoolArgs["bgp"] {
		var ip string
		processname := c.StringArgs["processname"]
		log.Debugln("bird: Looking for Bgp process")
		b := bgpFindOrCreate(processname)
		log.Debug("bird: Found BGP process %v", b.ProcessName)
		if c.BoolArgs["local"] || c.BoolArgs["neighbor"] {
			ip = c.StringArgs["IPv4"]
			as, err := strconv.Atoi(c.StringArgs["asnumber"])
			if err != nil {
				log.Errorln(err)
				return
			}
			if c.BoolArgs["local"] {
				log.Debug("bird: Setting local IP %v and AS %v\n", ip, as)
				b.LocalIP = ip
				b.LocalAS = as
			} else if c.BoolArgs["neighbor"] {
				log.Debug("bird: Setting neighbor IP %v and AS %v\n", ip, as)
				b.NeighborIP = ip
				b.NeighborAS = as
			}
		} else if c.BoolArgs["rrclient"] {
			b.RouteReflector = true
		} else if c.BoolArgs["filter"] {
			log.Debug("bird: adding filter %v", c.StringArgs["filtername"])
			if c.StringArgs["filtername"] != "all" {
				b.AdvertiseInternal = true
			}
			b.ExportNetworks[c.StringArgs["filtername"]] = true
		}
	} else if c.BoolArgs["routerid"] {
		birdData.RouterID = c.StringArgs["id"]
	}
}

func birdConfig() {
	log.Debugln("bird: Setting preparing template")
	t, err := template.New("bird").Parse(birdTmpl)
	if err != nil {
		log.Errorln(err)
		return
	}
	log.Debugln("bird: creating file")
	// First, IPv4
	f, err := os.Create(BIRD_CONFIG)
	if err != nil {
		log.Errorln(err)
		return
	}
	defer f.Close()
	log.Debugln("bird: executing template")
	err = t.Execute(f, birdData)
	if err != nil {
		log.Errorln(err)
		return
	}

	// Now, IPv6
	f, err = os.Create(BIRD6_CONFIG)
	if err != nil {
		log.Errorln(err)
		return
	}
	defer f.Close()

	// Weird hack: copy birdData and move Static6
	// into Static so we can use the same template
	bd2 := &Bird{
		Static:      birdData.Static6,
		NamedStatic: birdData.NamedStatic6,
		OSPF:        birdData.OSPF,
		RouterID:    birdData.RouterID,
		ExportOSPF:  birdData.ExportOSPF,
		IPv6:        true,
	}
	err = t.Execute(f, bd2)
	if err != nil {
		log.Errorln(err)
		return
	}
}

func birdRestart() {
	birdDaemon = restartDaemon(birdDaemon, "bird", "-f", "-s", "/bird.sock", "-P", "/bird.pid", "-c", BIRD_CONFIG)
	bird6Daemon = restartDaemon(bird6Daemon, "bird6", "-f", "-s", "/bird6.sock", "-P", "/bird6.pid", "-c", BIRD6_CONFIG)
}

// Returns OSPF Area for the router
func OSPFFindOrCreate(area string) *OSPF {
	if o, ok := birdData.OSPF[area]; ok {
		return o
	}
	o := &OSPF{
		Area:           area,
		Interfaces:     make(map[string]map[string]string),
		Prefixes:       make(map[string]bool),
		Filternetworks: make(map[string]bool),
	}
	birdData.OSPF[area] = o
	return o
}

// Networks returns the IPv6 or the IPv4 prefixes of the area. BIRD rejects a
// config with a prefix of the other version.
func (o *OSPF) Networks(ipv6 bool) []string {
	var res []string
	for _, p := range slices.Sorted(maps.Keys(o.Prefixes)) {
		if strings.Contains(p, ":") == ipv6 {
			res = append(res, p)
		}
	}
	return res
}

// Returns BGP Area for the router
func bgpFindOrCreate(bgpprocess string) *BGP {
	if b, ok := birdData.BGP[bgpprocess]; ok {
		return b
	}
	b := &BGP{
		ProcessName:    bgpprocess,
		ExportNetworks: make(map[string]bool),
	}
	birdData.BGP[bgpprocess] = b
	return b
}

// In case Minirouter does not get a router ID
func getRouterID() string {
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	p := make([]byte, 4)
	_, err := r.Read(p)
	if err != nil {
		log.Fatalln(err)
	}
	ip := net.IPv4(p[0], p[1], p[2], p[3])
	return ip.String()
}

// Generates the filter config lines for the template
func (b *BGP) GenerateFilter() string {
	filter := ""
	if _, ok := b.ExportNetworks["all"]; ok {
		filter = "source = RTS_BGP"
	}
	if b.AdvertiseInternal {
		for rt := range b.ExportNetworks {
			if rt != "all" {
				if filter != "" {
					filter += " || "
				}
				filter += "proto = \"static_" + rt + "\""
			}
		}
	}
	return filter
}

// birdTmpl prefixes a BGP process name of at most 60 characters with "bgp-":
// the name can be a BIRD keyword such as local, and "bgp_" starts keywords too.
var birdTmpl = `
# minirouter bird template

router id {{ .RouterID }};

protocol kernel {
        scan time 60;
        import none;
        export all;   # Actually insert routes into the kernel routing table
}

# The Device protocol is not a real routing protocol. It doesn't generate any
# routes and it only serves as a module for getting information about network
# interfaces from the kernel.
protocol device {
        scan time 60;
}

{{ $DOSTATIC := len .Static }}
{{ if ne $DOSTATIC 0 }}
#static routes
protocol static {
	check link;
{{ range $network, $nh := .Static }}
	route {{ $network }} via {{ $nh }};
{{ end }}
}
{{ end }}

{{ $DOSTATIC := len .NamedStatic }}
{{ if ne $DOSTATIC 0 }}
#Named static routes
{{ range $name, $network := .NamedStatic }}
protocol static 'static_{{$name}}'{
	import all;
{{ range $net, $nh := $network }}
	{{ if ne $nh "" }}
	route {{ $net }} via {{ $nh }};
	{{ else }}
	route {{ $net }} reject;
	{{ end }}
{{ end }}
}
{{ end }}
{{ end }}

{{ $DOOSPF := len .OSPF }}
{{ if ne $DOOSPF 0 }}
protocol ospf {
	import all;
	{{ if .ExportOSPF}}
	export filter {
		{{ range $v := .OSPF }}
		{{ range $f , $options := $v.Filternetworks }}
		if proto = "static_{{ $f }}" then
			accept;
		{{ end }}
		{{ end }}
	};
	{{ end }}
{{ range $v := .OSPF }}
	area {{ $v.Area }} {
		{{ with $v.Networks $.IPv6 }}
		networks {
			{{ range $p := . }}
			{{ $p }};
			{{ end }}
		};
		{{ end }}
		{{ range $int, $options := $v.Interfaces }}
		interface "{{ $int }}" {
			{{ range $k, $v := $options }}
			{{ $k }} {{ $v }};
			{{ end }}
		};
		{{ end }}
	};
{{ end }}
}
{{ end }}

{{ $DOBGP := len .BGP }}
{{ if ne $DOBGP 0 }}

{{ range $v := .BGP }}
protocol bgp '{{ if le (len $v.ProcessName) 60 }}bgp-{{ end }}{{ $v.ProcessName }}' {
	import all;
	local {{ $v.LocalIP }} as {{ $v.LocalAS }};
	neighbor {{ $v.NeighborIP }} as {{ $v.NeighborAS }};
	{{ if $v.RouteReflector }}
	rr client;
	{{ end }}
	{{ $EXPORT := len .ExportNetworks }}
	{{ if ne $EXPORT 0 }}
	export filter {
		if {{$v.GenerateFilter}} then
			accept;
		else reject;
	};
	{{ end }}
}
{{ end }}
{{ end }}

`
