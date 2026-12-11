// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package meshage

import (
	"fmt"
	"slices"
	"sort"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"pgregory.net/rapid"
)

// sortedMesh returns a copy of m with each list sorted.
func sortedMesh(m mesh) mesh {
	ret := mesh{}
	for k, v := range m {
		s := slices.Clone(v)
		sort.Strings(s)
		ret[k] = s
	}

	return ret
}

func copyMesh(m mesh) mesh {
	ret := mesh{}
	for k, v := range m {
		ret[k] = slices.Clone(v)
	}

	return ret
}

func TestGenerateEffectiveNetwork(t *testing.T) {
	tests := []struct {
		name       string
		network    mesh
		effective  mesh
		routes     map[string]string
		networkOut mesh
	}{
		{
			name: "empty",
		},
		{
			name:       "peer silent",
			network:    mesh{"a": {"b"}},
			networkOut: mesh{"a": {"b"}},
		},
		{
			name:       "pair",
			network:    mesh{"a": {"b"}, "b": {"a"}},
			effective:  mesh{"a": {"b"}, "b": {"a"}},
			routes:     map[string]string{"a": "a", "b": "b"},
			networkOut: mesh{"a": {"b"}, "b": {"a"}},
		},
		{
			name:       "line",
			network:    mesh{"a": {"b"}, "b": {"a", "c"}, "c": {"b"}},
			effective:  mesh{"a": {"b"}, "b": {"a", "c"}, "c": {"b"}},
			routes:     map[string]string{"a": "a", "b": "b", "c": "b"},
			networkOut: mesh{"a": {"b"}, "b": {"a", "c"}, "c": {"b"}},
		},
		{
			name:       "one-sided edge",
			network:    mesh{"a": {"b", "c"}, "b": {"a"}, "c": {}},
			effective:  mesh{"a": {"b"}, "b": {"a"}},
			routes:     map[string]string{"a": "a", "b": "b"},
			networkOut: mesh{"a": {"b", "c"}, "b": {"a"}, "c": {}},
		},
		{
			name:       "partition",
			network:    mesh{"a": {"b"}, "b": {"a"}, "c": {"d"}, "d": {"c"}},
			effective:  mesh{"a": {"b"}, "b": {"a"}},
			routes:     map[string]string{"a": "a", "b": "b"},
			networkOut: mesh{"a": {"b"}, "b": {"a"}},
		},
		{
			name:    "self isolated",
			network: mesh{"b": {"c"}, "c": {"b"}},
		},
	}

	opts := cmp.Options{cmpopts.EquateEmpty()}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := testNode(t, "a")
			n.network = copyMesh(tt.network)
			n.updateNetwork = true

			n.checkUpdateNetwork()

			if n.updateNetwork {
				t.Error("updateNetwork is still true")
			}
			if diff := cmp.Diff(tt.effective, sortedMesh(n.effectiveNetwork), opts); diff != "" {
				t.Errorf("effective network (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.routes, n.routes, opts); diff != "" {
				t.Errorf("routes (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.networkOut, n.network, opts); diff != "" {
				t.Errorf("network after (-want +got):\n%s", diff)
			}
		})
	}
}

func TestUpdateRouteWithNoNetwork(t *testing.T) {
	n := testNode(t, "a")

	n.updateRoute("x")

	if len(n.routes) != 0 {
		t.Errorf("routes = %v, want none", n.routes)
	}
}

// routeNode returns a node named name that knows network and has run
// checkUpdateNetwork.
func routeNode(name string, network mesh) *Node {
	n := &Node{
		name:             name,
		network:          copyMesh(network),
		effectiveNetwork: mesh{},
		routes:           map[string]string{},
		updateNetwork:    true,
	}
	n.checkUpdateNetwork()

	return n
}

// bfs returns the distance from s to each node of adj that s reaches.
func bfs(adj map[string]map[string]bool, s string) map[string]int {
	dist := map[string]int{s: 0}
	q := []string{s}
	for len(q) > 0 {
		v := q[0]
		q = q[1:]
		for w := range adj[v] {
			if _, ok := dist[w]; !ok {
				dist[w] = dist[v] + 1
				q = append(q, w)
			}
		}
	}

	return dist
}

// adjacency returns m as sets.
func adjacency(m mesh) map[string]map[string]bool {
	adj := map[string]map[string]bool{}
	for k, v := range m {
		adj[k] = map[string]bool{}
		for _, x := range v {
			adj[k][x] = true
		}
	}

	return adj
}

func TestRoutesReachEveryNode(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		k := rapid.IntRange(2, 12).Draw(t, "k")
		names := make([]string, k)
		adj := map[string]map[string]bool{}
		for i := range names {
			names[i] = fmt.Sprintf("n%d", i)
			adj[names[i]] = map[string]bool{}
		}
		link := func(i, j int) {
			adj[names[i]][names[j]] = true
			adj[names[j]][names[i]] = true
		}
		for i := 1; i < k; i++ {
			link(i, rapid.IntRange(0, i-1).Draw(t, fmt.Sprintf("parent%d", i)))
		}
		extra := rapid.IntRange(0, 2*k).Draw(t, "extra")
		for e := 0; e < extra; e++ {
			i := rapid.IntRange(0, k-1).Draw(t, "i")
			j := rapid.IntRange(0, k-1).Draw(t, "j")
			if i != j {
				link(i, j)
			}
		}

		network := mesh{}
		for v, ns := range adj {
			for w := range ns {
				network[v] = append(network[v], w)
			}
			sort.Strings(network[v])
		}

		nodes := map[string]*Node{}
		for _, s := range names {
			nodes[s] = routeNode(s, network)
		}

		for _, s := range names {
			n := nodes[s]
			if diff := cmp.Diff(adj, adjacency(n.effectiveNetwork)); diff != "" {
				t.Fatalf("%v: effective network (-want +got):\n%s", s, diff)
			}
			if n.routes[s] != s {
				t.Fatalf("%v: route to itself is %q", s, n.routes[s])
			}

			dist := bfs(adj, s)
			for _, dst := range names {
				if dst == s {
					continue
				}
				if !adj[s][n.routes[dst]] {
					t.Fatalf("%v: route to %v is %q, not a neighbor", s, dst, n.routes[dst])
				}

				cur, steps := s, 0
				for cur != dst && steps <= k {
					next := nodes[cur].routes[dst]
					if !adj[cur][next] {
						t.Fatalf("walk %v to %v: %v routes to %q, not a neighbor", s, dst, cur, next)
					}
					cur = next
					steps++
				}
				if cur != dst || steps != dist[dst] {
					t.Fatalf("walk %v to %v: %v steps to %v, want %v steps", s, dst, steps, cur, dist[dst])
				}
			}
		}
	})
}

func TestEffectiveNetworkKeepsMutualComponent(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		k := rapid.IntRange(1, 10).Draw(t, "k")
		names := make([]string, k)
		for i := range names {
			names[i] = fmt.Sprintf("n%d", i)
		}

		network := mesh{}
		for i, v := range names {
			others := slices.Concat(names[:i], names[i+1:])
			var claims []string
			if len(others) > 0 {
				claims = rapid.SliceOfDistinct(rapid.SampledFrom(others), rapid.ID[string]).Draw(t, "claims-"+v)
			}
			sort.Strings(claims)
			network[v] = claims
		}

		claimed := adjacency(network)
		mutual := map[string]map[string]bool{}
		for v, ns := range claimed {
			for w := range ns {
				if claimed[w][v] {
					if mutual[v] == nil {
						mutual[v] = map[string]bool{}
					}
					mutual[v][w] = true
				}
			}
		}
		component := bfs(mutual, "n0")

		n := routeNode("n0", network)

		if len(component) == 1 {
			if len(n.effectiveNetwork) != 0 || len(n.routes) != 0 {
				t.Fatalf("n0 has no mutual peer, but effective = %v, routes = %v", n.effectiveNetwork, n.routes)
			}

			return
		}

		want := map[string]map[string]bool{}
		for v := range component {
			want[v] = map[string]bool{}
			for w := range mutual[v] {
				want[v][w] = true
			}
		}
		if diff := cmp.Diff(want, adjacency(n.effectiveNetwork)); diff != "" {
			t.Fatalf("effective network (-want +got):\n%s", diff)
		}

		var wantKeys, gotKeys []string
		for v := range component {
			wantKeys = append(wantKeys, v)
		}
		for v := range n.routes {
			gotKeys = append(gotKeys, v)
		}
		sort.Strings(wantKeys)
		sort.Strings(gotKeys)
		if diff := cmp.Diff(wantKeys, gotKeys); diff != "" {
			t.Fatalf("route keys (-want +got):\n%s", diff)
		}
	})
}
