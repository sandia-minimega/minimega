// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package ron

import (
	"reflect"
	"testing"
	"time"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

func TestCommandCopy(t *testing.T) {
	level := log.DEBUG

	c := &Command{
		ID:         1,
		Serial:     3,
		Background: true,
		Command:    []string{"echo", "hello"},
		FilesSend:  []string{"send"},
		FilesRecv:  []string{"recv"},
		ConnTest:   &ConnTest{Endpoint: "tcp://10.0.0.1:80", Wait: time.Second, Packet: []byte{1}},
		PID:        2,
		KillAll:    "name",
		Level:      &level,
		Filter:     &Filter{UUID: "uuid", Tags: map[string]string{"k": "v"}},
		CheckedIn:  []string{"client"},
		Issued:     3,
		Prefix:     "prefix",
		Once:       true,
		Stdin:      "in",
		Stdout:     "out",
		Stderr:     "err",
		Session:    SessionUser,
		Timeout:    time.Minute,
	}

	// every exported field must be set for the comparison below to cover it
	v := reflect.ValueOf(*c)
	for i := 0; i < v.NumField(); i++ {
		if v.Type().Field(i).IsExported() && v.Field(i).IsZero() {
			t.Fatalf("field %s is not set", v.Type().Field(i).Name)
		}
	}

	if got := c.Copy(); !reflect.DeepEqual(got, c) {
		t.Fatalf("got %+v, want %+v", got, c)
	}
}

func TestFilterString(t *testing.T) {
	for _, tc := range []struct {
		filter *Filter
		want   string
	}{
		{nil, ""},
		{&Filter{}, ""},
		{
			&Filter{UUID: "a", Hostname: "b", Arch: "c", OS: "d", IP: "e", MAC: "f", Tags: map[string]string{"k": "v"}},
			"uuid=a && hostname=b && arch=c && os=d && ip=e && mac=f && k=v",
		},
		{&Filter{Tags: map[string]string{"k": ""}}, "k="},
		{&Filter{Tags: map[string]string{"k": ""}, HasTags: map[string]bool{"k": true}}, "tag=k"},
	} {
		if got := tc.filter.String(); got != tc.want {
			t.Errorf("String of %#v = %q, want %q", tc.filter, got, tc.want)
		}
	}
}

func TestClientMatches(t *testing.T) {
	c := &Client{UUID: "A", Hostname: "b", Arch: "amd64", OS: "linux", Tags: map[string]string{"k": "v", "empty": ""}}
	has := func(k string) Filter {
		return Filter{Tags: map[string]string{k: ""}, HasTags: map[string]bool{k: true}}
	}

	for _, tc := range []struct {
		filter Filter
		want   bool
	}{
		{Filter{UUID: "A", Hostname: "b", Arch: "amd64", OS: "linux"}, true},
		// Bug: a filter in lower case did not match a UUID with upper case
		{Filter{UUID: "a"}, true},
		{Filter{UUID: "x"}, false},
		{Filter{Hostname: "x"}, false},
		{Filter{Arch: "amd64"}, true},
		{Filter{Arch: "arm64"}, false},
		{Filter{OS: "linux"}, true},
		{Filter{OS: "windows"}, false},
		{Filter{Arch: "amd64", OS: "windows"}, false},
		{Filter{Tags: map[string]string{"k": "v"}}, true},
		{Filter{Tags: map[string]string{"k": ""}}, false},
		{Filter{Tags: map[string]string{"none": ""}}, true},
		// Bug: a filter on a key matched the clients that do not have the tag
		{has("k"), true},
		{has("empty"), true},
		{has("none"), false},
	} {
		if got := c.Matches(&tc.filter); got != tc.want {
			t.Errorf("Matches(%v) = %v, want %v", &tc.filter, got, tc.want)
		}
	}
}
