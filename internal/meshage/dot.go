// Copyright (2012) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package meshage

import (
	"fmt"
)

// Dot returns a graphviz 'dotfile' string representing the topology known to the node.
func (n *Node) Dot() string {
	n.meshLock.Lock()
	defer n.meshLock.Unlock()

	var ret string

	// the names need quotes: graphviz refuses compute-1 with none
	ret = fmt.Sprintf("graph %q {\n", n.name)
	ret += "size=\"8,11\";\n"
	ret += "overlap=false;\n"
	ret += fmt.Sprintf("Legend [shape=box, shape=plaintext, label=\"total=%d\"];\n", len(n.effectiveNetwork))

	// we avoid listing a connection twice by maintaining a list of visited nodes.
	// when emitting edges, we don't list those when the node has already been visited.
	visited := make(map[string]bool)

	for k, v := range n.effectiveNetwork {
		var color string
		if k == n.name {
			color = "red"
		} else {
			color = "green"
		}
		ret += fmt.Sprintf("%q [style=filled, color=%s];\n", k, color)
		for _, c := range v {
			if _, ok := visited[c]; !ok {
				ret += fmt.Sprintf("%q -- %q\n", k, c)
			}
		}
		ret += "\n"
		visited[k] = true
	}
	ret += "}"
	return ret
}
