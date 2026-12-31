package main

import (
	"os/exec"
	"regexp"
	"strings"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func init() {
	minicli.Register(&minicli.Handler{
		Patterns: []string{
			"route <add,> default gw <gw>",
			"route <del,> default",
		},
		Call: handleRoute,
	})
}

// noDefaultRoute matches the ip error when there is no default route to delete.
var noDefaultRoute = regexp.MustCompile("No such process|FIB table does not exist|not supported")

func handleRoute(c *minicli.Command, r chan<- minicli.Responses) {
	defer func() {
		r <- nil
	}()

	// "route del default" has no gateway
	setDefaultRoute(c.StringArgs["gw"])
}

// setDefaultRoute sets the default route for the IP version of gw and removes
// the other. Its routes have protocol static, so those of DHCP and bird6 stay.
func setDefaultRoute(gw string) {
	for _, version := range []string{"-4", "-6"} {
		if gw != "" && strings.Contains(gw, ":") == (version == "-6") {
			log.Debug("setting default gw: %v", gw)

			out, err := exec.Command("ip", version, "route", "replace", "default", "via", gw, "protocol", "static").CombinedOutput()
			if err != nil {
				log.Error("unable to set default route: %v: %v", err, string(out))
			}
			continue
		}

		log.Debug("deleting default route: %v", version)

		args := []string{version, "route", "del", "default", "protocol", "static"}
		if gw == "" && version == "-4" && !usesDHCP() {
			args = args[:4] // of any protocol
		}
		out, err := exec.Command("ip", args...).CombinedOutput()
		// suppress error if we tried to delete a default route when there
		// wasn't one, or when the kernel has no IPv6
		if err != nil && !noDefaultRoute.Match(out) {
			log.Error("unable to delete default route: %v: %v", err, string(out))
		}
	}
}
