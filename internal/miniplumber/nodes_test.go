// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniplumber

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"pgregory.net/rapid"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
	"github.com/sandia-minimega/minimega/v2/internal/meshtest"
	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// join returns a plumber on a new node of net.
func join(net *meshtest.Net, name string) *Plumber {
	n := net.Join(name, nil)
	p := newPlumber(n)
	n.Deliver(p.Messages)

	return p
}

// drained is a reader and the values that it got.
type drained struct {
	r *Reader

	mu  sync.Mutex
	got []string
}

// drain adds a reader to pipe that takes each value until the test ends.
func drain(t interface{ Cleanup(func()) }, p *Plumber, pipe string) *drained {
	d := &drained{r: p.NewReader(pipe)}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for v := range d.r.C {
			d.mu.Lock()
			d.got = append(d.got, v)
			d.mu.Unlock()
		}
	}()

	t.Cleanup(func() {
		d.r.Close()
		<-done
	})

	return d
}

func (d *drained) lines() []string {
	d.mu.Lock()
	defer d.mu.Unlock()

	return slices.Clone(d.got)
}

// sum returns how many values the readers got, in total and each.
func sum(readers []*drained) (int, []int) {
	n, each := 0, []int{}
	for _, d := range readers {
		each = append(each, len(d.lines()))
		n += each[len(each)-1]
	}

	return n, each
}

// expect waits until each reader has as many values as want, and compares them.
func expect(t *testing.T, want []string, readers ...*drained) {
	t.Helper()

	for i, d := range readers {
		polltest.Until(t, fmt.Sprintf("reader %d has %q", i, want), func() bool { return len(d.lines()) >= len(want) })
		if diff := cmp.Diff(want, d.lines()); diff != "" {
			t.Errorf("values of reader %d mismatch (-want +got):\n%s", i, diff)
		}
	}
}

// named returns the pipe with that name, or nil.
func named(p *Plumber, name string) *Pipe {
	for _, pp := range p.Pipes() {
		if pp.Name() == name {
			return pp
		}
	}

	return nil
}

// idle waits until Write has no value left to send to pipe.
func idle(t *testing.T, p *Plumber, pipe string) {
	t.Helper()

	polltest.Until(t, "the writes to "+pipe+" end", func() bool {
		pp := named(p, pipe)
		pp.lock.Lock()
		defer pp.lock.Unlock()

		return !pp.writing
	})
}

// untilViaHost waits until p sends the values of pipe to host.
func untilViaHost(t *testing.T, p *Plumber, pipe, host string) {
	t.Helper()

	polltest.Until(t, "the via host of "+pipe+" is "+host, func() bool {
		pp := named(p, pipe)
		if pp == nil {
			return false
		}
		pp.lock.Lock()
		defer pp.lock.Unlock()

		return pp.viaHost == host
	})
}

// logged keeps the log until the test ends, and returns a function that counts
// the lines with a text.
func logged(t *testing.T) func(text string) int {
	t.Helper()

	ring := log.NewRing(4096)
	log.AddLogRing(t.Name(), ring, log.DEBUG)
	t.Cleanup(func() { log.DelLogger(t.Name()) })

	return func(text string) int {
		n := 0
		for _, line := range ring.Dump() {
			if strings.Contains(line, text) {
				n++
			}
		}

		return n
	}
}

// untilLogged waits until the log has a line with text.
func untilLogged(t *testing.T, count func(string) int, text string) {
	t.Helper()

	polltest.Until(t, fmt.Sprintf("the log has %q", text), func() bool { return count(text) > 0 })
}

// numbers returns the lines "0\n" to n-1.
func numbers(n int) []string {
	var ret []string
	for i := 0; i < n; i++ {
		ret = append(ret, strconv.Itoa(i)+"\n")
	}

	return ret
}

func TestNewNilNode(t *testing.T) {
	for _, mode := range []int{MODE_ALL, MODE_RR} {
		t.Run(strconv.Itoa(mode), func(t *testing.T) {
			var n *meshage.Node
			p := New(n)
			p.Mode("foo", mode)
			d := drain(t, p, "foo")

			p.Write("foo", "x")
			expect(t, []string{"x\n"}, d)
		})
	}
}

// TestNewWithNode checks that a plumber with a node reads its messages.
func TestNewWithNode(t *testing.T) {
	p := New(&meshage.Node{})
	d := drain(t, p, "foo")

	p.Messages <- &meshage.Message{Body: Message{
		Type: MESSAGE_FORWARD,
		Pipe: "foo",
		Data: map[int64]string{d.r.ID: "x"},
	}}
	expect(t, []string{"x\n"}, d)
}

func TestModes(t *testing.T) {
	const values = 40

	for _, tt := range []struct {
		mode int
		name string
	}{
		{MODE_ALL, "all"},
		{MODE_RR, "round-robin"},
		{MODE_RND, "random"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			net := meshtest.New()
			a, b, c := join(net, "a"), join(net, "b"), join(net, "c")
			a.Mode("foo", tt.mode)
			readers := []*drained{drain(t, a, "foo"), drain(t, a, "foo"), drain(t, b, "foo"), drain(t, c, "foo")}

			for i := 0; i < values; i++ {
				a.Write("foo", strconv.Itoa(i))
			}
			idle(t, a, "foo")

			if tt.mode == MODE_ALL {
				expect(t, numbers(values), readers...)
			} else {
				polltest.Until(t, "each value arrives", func() bool {
					n, _ := sum(readers)
					return n >= values
				})

				var got []string
				for _, d := range readers {
					got = append(got, d.lines()...)
				}
				if diff := cmp.Diff(slices.Sorted(slices.Values(numbers(values))), slices.Sorted(slices.Values(got))); diff != "" {
					t.Errorf("values of all readers mismatch (-want +got):\n%s", diff)
				}
			}
			_, each := sum(readers)
			if tt.mode == MODE_RR && !slices.Equal(each, []int{10, 10, 10, 10}) {
				t.Errorf("values of each reader: %v, want 10 each", each)
			}
			if tt.mode == MODE_RND && slices.Max(each) == values {
				t.Errorf("values of each reader: %v, want more than one reader", each)
			}

			// only a value for a local reader sets Last
			last := ""
			for _, v := range numbers(values) {
				if slices.Contains(readers[0].lines(), v) || slices.Contains(readers[1].lines(), v) {
					last = v
				}
			}

			pipes := a.Pipes()
			if len(pipes) != 1 {
				t.Fatalf("%d pipes, want 1", len(pipes))
			}
			pp := pipes[0]
			got := fmt.Sprintf("%v %v readers=%v writers=%v messages=%v last=%q via=%q",
				pp.Name(), pp.Mode(), pp.NumReaders(), pp.NumWriters(), pp.NumMessages(), pp.Last(), pp.GetVia())
			want := fmt.Sprintf(`foo %v readers=2 writers=0 messages=40 last=%q via=""`, tt.name, last)
			if got != want {
				t.Errorf("pipe = %s, want %s", got, want)
			}
		})
	}
}

// TestRoundRobin checks that each value goes to one reader, and that the
// readers of all nodes get the same number of values, plus or minus one.
func TestRoundRobin(t *testing.T) {
	rapid.Check(t, func(r *rapid.T) {
		net := meshtest.New()

		var plumbers []*Plumber
		var readers []*drained
		for i, n := range rapid.SliceOfN(rapid.IntRange(0, 3), 1, 3).Draw(r, "readers") {
			p := join(net, strconv.Itoa(i))
			plumbers = append(plumbers, p)
			for ; n > 0; n-- {
				readers = append(readers, drain(r, p, "foo"))
			}
		}

		p := plumbers[rapid.IntRange(0, len(plumbers)-1).Draw(r, "writer")]
		p.Mode("foo", MODE_RR)
		writes := rapid.IntRange(1, 20).Draw(r, "writes")
		for i := 0; i < writes; i++ {
			p.Write("foo", strconv.Itoa(i))
		}
		idle(t, p, "foo")

		if got := named(p, "foo").NumMessages(); got != int64(writes) {
			r.Errorf("NumMessages = %d, want %d", got, writes)
		}
		if len(readers) == 0 {
			// with no reader to choose, a value goes to all, which sets Last
			if got, want := named(p, "foo").Last(), numbers(writes)[writes-1]; got != want {
				r.Errorf("Last = %q, want %q", got, want)
			}
			return
		}

		polltest.Until(t, "each value arrives", func() bool {
			n, _ := sum(readers)
			return n >= writes
		})
		n, each := sum(readers)
		if n != writes || slices.Max(each)-slices.Min(each) > 1 {
			r.Errorf("%d writes gave %v", writes, each)
		}
	})
}

// TestPipeTree checks the values and the counts of pipelines that connect pipes:
// p0 feeds p1 and p2, p1 feeds p3 and p4, and p2 feeds p5 and p6.
func TestPipeTree(t *testing.T) {
	p := New(nil)
	for _, pl := range []string{"p0 p1", "p0 p2", "p1 p3", "p1 p4", "p2 p5", "p2 p6"} {
		if err := p.Plumb(strings.Fields(pl)...); err != nil {
			t.Fatalf("Plumb returned error: %v", err)
		}
	}

	// table returns the readers, the writers, and the count of each pipe
	table := func() (res []string) {
		for _, pp := range p.Pipes() {
			res = append(res, fmt.Sprint(pp.Name(), " ", pp.NumReaders(), " ", pp.NumWriters(), " ", pp.NumMessages()))
		}
		return res
	}
	want := []string{"p0 2 0 0", "p1 2 1 0", "p2 2 1 0", "p3 0 1 0", "p4 0 1 0", "p5 0 1 0", "p6 0 1 0"}
	if diff := cmp.Diff(want, table()); diff != "" {
		t.Errorf("pipes before the first write (-want +got):\n%s", diff)
	}

	var leaves []*drained
	for _, pipe := range []string{"p3", "p4", "p5", "p6"} {
		leaves = append(leaves, drain(t, p, pipe))
	}
	p.Write("p0", "all")
	expect(t, []string{"all\n"}, leaves...)

	parents := []string{"p0", "p1", "p2"}
	for _, pipe := range parents {
		p.Mode(pipe, MODE_RR)
	}
	for _, v := range numbers(4) {
		p.Write("p0", v)
	}
	polltest.Until(t, "each value arrives", func() bool {
		n, _ := sum(leaves)
		return n >= 8
	})
	want = []string{"p0 2 0 5", "p1 2 1 3", "p2 2 1 3", "p3 1 1 2", "p4 1 1 2", "p5 1 1 2", "p6 1 1 2"}
	if diff := cmp.Diff(want, table()); diff != "" {
		t.Errorf("pipes after the last write (-want +got):\n%s", diff)
	}

	// a pipeline ends after its last value, so no value is on its way after this
	for _, pipe := range parents {
		if err := p.PipeDelete(pipe); err != nil {
			t.Fatalf("PipeDelete returned error: %v", err)
		}
		polltest.Until(t, "the pipelines from "+pipe+" end", func() bool {
			return !slices.ContainsFunc(p.Pipelines(), func(pl string) bool { return strings.HasPrefix(pl, pipe+" ") })
		})
	}

	var got []string
	for i, d := range leaves {
		lines := d.lines()
		if len(lines) != 2 || lines[0] != "all\n" {
			t.Errorf("values of p%d: %q, want all and one number", i+3, lines)
		}
		got = append(got, lines[1:]...)
	}
	slices.Sort(got)
	if diff := cmp.Diff(numbers(4), got); diff != "" {
		t.Errorf("numbers of p3 to p6 (-want +got):\n%s", diff)
	}
}

// TestViaOverNodes uses a via that changes its own output, so a value that
// passes it twice is not the same.
func TestViaOverNodes(t *testing.T) {
	net := meshtest.New()
	a, b, c := join(net, "a"), join(net, "b"), join(net, "c")
	onA, onB := drain(t, a, "foo"), drain(t, b, "foo")

	a.Via("foo", []string{"tr", "a-y", "b-z"})
	untilViaHost(t, b, "foo", "a")
	untilViaHost(t, c, "foo", "a")
	if got, want := named(a, "foo").GetVia(), "tr a-y b-z"; got != want {
		t.Errorf("GetVia = %q, want %q", got, want)
	}

	a.Write("foo", "a")
	expect(t, []string{"b\n"}, onA, onB)
	c.Write("foo", "k")
	expect(t, []string{"b\n", "l\n"}, onA, onB)

	idle(t, a, "foo")
	a.Via("foo", []string{})
	untilViaHost(t, b, "foo", "b")
	untilViaHost(t, c, "foo", "c")
	if got := named(a, "foo").GetVia(); got != "" {
		t.Errorf("GetVia after the clear = %q, want none", got)
	}

	a.Write("foo", "a")
	expect(t, []string{"b\n", "l\n", "a\n"}, onA, onB)
	c.Write("foo", "k")
	expect(t, []string{"b\n", "l\n", "a\n", "k\n"}, onA, onB)
}

// Bug: a via got a value without its newline for a reader on another node.
func TestViaInput(t *testing.T) {
	for _, tt := range []struct {
		name string
		mode int
		each int // the least number of values for each reader
	}{
		{"all", MODE_ALL, 2},
		{"round-robin", MODE_RR, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			net := meshtest.New()
			a, b := join(net, "a"), join(net, "b")
			a.Mode("foo", tt.mode)
			a.Via("foo", []string{"wc", "-l"})
			readers := []*drained{drain(t, a, "foo"), drain(t, b, "foo")}

			for _, v := range []string{"x", "x\n"} {
				a.Write("foo", v)
			}
			idle(t, a, "foo")

			for i, d := range readers {
				polltest.Until(t, fmt.Sprintf("reader %d has its values", i), func() bool { return len(d.lines()) >= tt.each })
				for _, v := range d.lines() {
					if strings.TrimSpace(v) != "1" {
						t.Errorf("the via counted %q newlines for reader %d, want 1", v, i)
					}
				}
			}
		})
	}
}

func TestViaFails(t *testing.T) {
	commands := []struct {
		command []string
		want    string
	}{
		{[]string{"sh", "-c", "echo via-broke >&2; exit 3"}, "exit status 3: via-broke"},
		{[]string{"no-such-command"}, `"no-such-command": executable file not found`},
	}

	for _, tt := range []struct {
		name string
		mesh bool
		mode int
	}{
		{"mesh", true, MODE_ALL},
		{"no mesh, all", false, MODE_ALL},
		{"no mesh, round-robin", false, MODE_RR},
	} {
		t.Run(tt.name, func(t *testing.T) {
			count := logged(t)

			p := New(nil)
			var readers []*drained
			if tt.mesh {
				net := meshtest.New()
				p = join(net, "a")
				readers = append(readers, drain(t, join(net, "b"), "foo"))
			}
			readers = append(readers, drain(t, p, "foo"))
			p.Mode("foo", tt.mode)

			for _, c := range commands {
				p.Via("foo", c.command)
				p.Write("foo", "lost")
				untilLogged(t, count, c.want)
				idle(t, p, "foo")
			}

			p.Via("foo", nil)
			p.Write("foo", "next")
			expect(t, []string{"next\n"}, readers...)
		})
	}
}

func TestPipelineOverNodes(t *testing.T) {
	const values = 20

	net := meshtest.New()
	a, b, c := join(net, "a"), join(net, "b"), join(net, "c")
	d := drain(t, c, "bar")
	plumbAndWait(t, b, "foo", "cat", "bar")

	for i := 0; i < values; i++ {
		a.Write("foo", strconv.Itoa(i))
	}
	expect(t, numbers(values), d)

	// a node that receives the values counts them, as the node that writes does
	for _, tt := range []struct {
		node             string
		p                *Plumber
		pipe             string
		readers, writers int
	}{
		{"a", a, "foo", 0, 0},
		{"b", b, "foo", 1, 0},
		{"b", b, "bar", 0, 1},
		{"c", c, "bar", 1, 0},
	} {
		pp := named(tt.p, tt.pipe)
		// a node counts a value after it sent the value to the other nodes
		polltest.Until(t, fmt.Sprintf("pipe %v on %v counts each value", tt.pipe, tt.node), func() bool { return pp.NumMessages() >= values })
		got := fmt.Sprintf("readers=%v writers=%v messages=%v last=%q", pp.NumReaders(), pp.NumWriters(), pp.NumMessages(), pp.Last())
		want := fmt.Sprintf(`readers=%v writers=%v messages=%v last="19\n"`, tt.readers, tt.writers, values)
		if got != want {
			t.Errorf("pipe %v on %v: %v, want %v", tt.pipe, tt.node, got, want)
		}
	}

	if err := b.PipelineDeleteAll(); err != nil {
		t.Fatalf("PipelineDeleteAll returned error: %v", err)
	}
	waitForPipeline(t, b)
}

// TestSilentNode checks that a node that does not answer costs only the values
// that go to one reader, which can be on that node.
func TestSilentNode(t *testing.T) {
	old := queryTimeout
	queryTimeout = 50 * time.Millisecond
	t.Cleanup(func() { queryTimeout = old })
	count := logged(t)

	net := meshtest.New()
	a := join(net, "a")
	net.Join("silent", nil)
	readers := []*drained{drain(t, a, "foo"), drain(t, a, "foo")}

	a.Mode("foo", MODE_RR)
	a.Write("foo", "lost")
	untilLogged(t, count, "timeout")
	idle(t, a, "foo")

	a.Mode("foo", MODE_ALL)
	a.Write("foo", "x")
	expect(t, []string{"x\n"}, readers...)

	// a via needs the readers of the other nodes, but not for the local ones
	a.Via("bar", []string{"cat"})
	d := drain(t, a, "bar")
	a.Write("bar", "z")
	polltest.Until(t, "the second timeout", func() bool { return count("timeout") == 2 })

	a.Via("bar", nil)
	a.Write("bar", "y")
	expect(t, []string{"z\n", "y\n"}, d)
}

// TestModeDuringQuery sets the mode all while a round-robin value waits for the
// readers of another node.
func TestModeDuringQuery(t *testing.T) {
	count := logged(t)

	net := meshtest.New()
	a := join(net, "a")
	peer := net.Join("peer", nil)
	readers := []*drained{drain(t, a, "foo"), drain(t, a, "foo")}
	next := func() (m Message) {
		t.Helper()
		polltest.Within(t, "the message to the peer", func() { m = (<-peer.Receive()).Body.(Message) })
		return m
	}

	a.Mode("foo", MODE_RR)
	a.Write("foo", "x")
	query := next()
	if query.Type != MESSAGE_QUERY {
		t.Fatalf("message type = %d, want a query", query.Type)
	}

	a.Mode("foo", MODE_ALL)
	answer := Message{TID: query.TID, From: "peer", Type: MESSAGE_QUERY_RESPONSE, Pipe: "foo", Readers: []int64{1}}
	if _, err := peer.Set([]string{"a"}, answer); err != nil {
		t.Fatal(err)
	}

	expect(t, []string{"x\n"}, readers...)
	want := Message{From: "a", Type: MESSAGE_FORWARD, Pipe: "foo", Data: map[int64]string{SCHEDULE_ALL: "x"}}
	if diff := cmp.Diff(want, next()); diff != "" {
		t.Errorf("message to the peer mismatch (-want +got):\n%s", diff)
	}
	if got := count("got response: "); got != 1 {
		t.Errorf("%d log lines for the answer, want 1", got)
	}
}

// Bug: when one node gave no ACK, the readers on the sending node did not get the
// value, but the readers on the other nodes did.
func TestForwardErrorLocalReaders(t *testing.T) {
	for _, tt := range []struct {
		name string
		via  []string
		send func(t *testing.T, a *Plumber)
	}{
		{"pipe", nil, func(_ *testing.T, a *Plumber) { a.Write("foo", "x") }},
		{"pipe with a via", []string{"cat"}, func(_ *testing.T, a *Plumber) { a.Write("foo", "x") }},
		// "minimega -pipe" and "miniccc -pipe"
		{"writer", nil, func(_ *testing.T, a *Plumber) {
			w := a.NewWriter("foo")
			w <- "x"
			close(w)
		}},
		{"plumb", nil, func(t *testing.T, a *Plumber) {
			if err := a.Plumb("echo x", "foo"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			count := logged(t)

			net := meshtest.New()
			a, b, _ := join(net, "a"), join(net, "b"), join(net, "c")
			readers := []*drained{drain(t, a, "foo"), drain(t, b, "foo")}
			a.Via("foo", tt.via)
			net.SetHook(func(_, to string, body interface{}) (bool, error) {
				if to == "c" && body.(*Message).Type == MESSAGE_FORWARD {
					return false, errors.New("no ACK from c")
				}
				return true, nil
			})

			tt.send(t, a)
			expect(t, []string{"x\n"}, readers...)
			untilLogged(t, count, "no ACK from c")
		})
	}
}

// TestMeshErrors checks that each message that the mesh cannot send is logged,
// and that the plumber still works after it.
func TestMeshErrors(t *testing.T) {
	for _, tt := range []struct {
		name string
		typ  int
		send func(t *testing.T, a *Plumber, peer *meshtest.Node)
	}{
		{"query", MESSAGE_QUERY, func(_ *testing.T, a *Plumber, _ *meshtest.Node) {
			a.Mode("foo", MODE_RR)
			a.Write("foo", "lost")
		}},
		{"answer", MESSAGE_QUERY_RESPONSE, func(t *testing.T, _ *Plumber, peer *meshtest.Node) {
			if _, err := peer.Set([]string{"a"}, Message{TID: 1, From: "peer", Type: MESSAGE_QUERY, Pipe: "foo"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"via host", MESSAGE_VIA_HOST, func(_ *testing.T, a *Plumber, _ *meshtest.Node) {
			a.Via("foo", []string{"cat"})
		}},
		{"via write", MESSAGE_VIA_WRITE, func(t *testing.T, a *Plumber, peer *meshtest.Node) {
			if _, err := peer.Set([]string{"a"}, Message{From: "peer", Type: MESSAGE_VIA_HOST, Pipe: "foo", Value: "peer"}); err != nil {
				t.Fatal(err)
			}
			untilViaHost(t, a, "foo", "peer")
			a.Write("foo", "lost")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			count := logged(t)

			net := meshtest.New()
			a := join(net, "a")
			peer := net.Join("peer", nil)
			d := drain(t, a, "foo")
			net.SetHook(func(from, _ string, body interface{}) (bool, error) {
				if from == "a" && body.(*Message).Type == tt.typ {
					return false, fmt.Errorf("no ACK of a message of type %d", tt.typ)
				}
				return true, nil
			})

			tt.send(t, a, peer)
			untilLogged(t, count, fmt.Sprintf("no ACK of a message of type %d", tt.typ))
			idle(t, a, "foo")

			net.SetHook(nil)
			a.Mode("foo", MODE_ALL)
			a.Via("foo", nil)
			a.Write("foo", "next")
			expect(t, []string{"next\n"}, d)
		})
	}
}

func TestLog(t *testing.T) {
	for _, tt := range []struct {
		name string
		mode int
	}{
		{"all", MODE_ALL},
		{"round-robin", MODE_RR},
	} {
		t.Run(tt.name, func(t *testing.T) {
			count := logged(t)
			p := New(nil)

			p.Log("new", true)
			present := drain(t, p, "present")
			p.Log("present", true)

			for pipe, d := range map[string]*drained{"new": drain(t, p, "new"), "present": present} {
				p.Mode(pipe, tt.mode)
				for _, v := range []string{"one", "two"} {
					p.Write(pipe, v)
				}
				expect(t, []string{"one\n", "two\n"}, d)
				for _, v := range []string{"one", "two"} {
					if got := count(fmt.Sprintf("pipe %s: %s", pipe, v)); got != 1 {
						t.Errorf("%d log lines for the value %q of %s, want 1", got, v, pipe)
					}
				}

				p.Log(pipe, false)
				p.Write(pipe, "quiet")
				expect(t, []string{"one\n", "two\n", "quiet\n"}, d)
				if got := count(fmt.Sprintf("pipe %s: quiet", pipe)); got != 0 {
					t.Errorf("%d log lines for a value of %s after Log(false), want 0", got, pipe)
				}
			}
		})
	}
}

// FuzzHandleMessage sends any message to a plumber, and checks that the plumber
// still answers a query after it.
func FuzzHandleMessage(f *testing.F) {
	const queryTID = 99

	for typ := MESSAGE_FORWARD; typ <= MESSAGE_VIA_HOST+1; typ++ {
		f.Add(typ, "foo", "value", int64(SCHEDULE_ALL), int64(1), "peer")
		f.Add(typ, "", "", int64(5), int64(0), "")
	}

	net := meshtest.New()
	p := join(net, "a")
	peer := net.Join("peer", nil)

	f.Fuzz(func(t *testing.T, typ int, pipe, value string, reader, tid int64, from string) {
		if tid == queryTID {
			t.Skip("the TID of the query")
		}

		d := drain(t, p, pipe)
		for _, m := range []Message{
			{TID: tid, From: from, Type: typ, Pipe: pipe, Data: map[int64]string{reader: value}, Readers: []int64{reader}, Value: value},
			{TID: queryTID, From: "peer", Type: MESSAGE_QUERY, Pipe: pipe},
		} {
			if _, err := peer.Set([]string{"a"}, m); err != nil {
				t.Fatal(err)
			}
		}

		polltest.Within(t, "the answer to the query", func() {
			for m := range peer.Receive() {
				answer := m.Body.(Message)
				if answer.TID != queryTID {
					continue
				}
				if diff := cmp.Diff([]int64{d.r.ID}, answer.Readers); diff != "" {
					t.Errorf("readers in the answer mismatch (-want +got):\n%s", diff)
				}
				return
			}
		})

		if err := p.PipeDeleteAll(); err != nil {
			t.Fatalf("PipeDeleteAll returned error: %v", err)
		}
	})
}
