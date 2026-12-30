package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/polltest"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	irc "github.com/thoj/go-ircevent"
	"pgregory.net/rapid"
)

// ircPeer joins #a, says hello and parts until done is closed, and counts JOIN/PRIVMSG
// lines from nicks that are not peers, which can only be the client under test. It
// speaks raw IRC, because go-ircevent keeps its HitFunc in a global.
func ircPeer(t *testing.T, addr, nick string, seen *atomic.Int32, done <-chan struct{}) {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Error(err)
		return
	}
	defer conn.Close()

	var wmu sync.Mutex
	send := func(format string, a ...any) {
		wmu.Lock()
		defer wmu.Unlock()
		fmt.Fprintf(conn, format+"\r\n", a...)
	}

	go func() {
		s := bufio.NewScanner(conn)
		for s.Scan() {
			line := s.Text()
			if strings.HasPrefix(line, "PING") {
				send("PONG%s", strings.TrimPrefix(line, "PING"))
				continue
			}
			f := strings.Fields(line)
			if len(f) < 2 || (f[1] != "JOIN" && f[1] != "PRIVMSG") {
				continue
			}
			from, _, _ := strings.Cut(strings.TrimPrefix(f[0], ":"), "!")
			if !strings.HasPrefix(from, "peer") {
				seen.Add(1)
			}
		}
	}()

	send("NICK %s", nick)
	send("USER %s 0 * :%s", nick, nick)
	for {
		select {
		case <-done:
			send("QUIT")
			return
		default:
		}
		send("JOIN #a")
		time.Sleep(5 * time.Millisecond)
		// the client gets this PRIVMSG while it is in #a, so its PRIVMSG
		// callback runs during the churn too
		send("PRIVMSG #a :hello")
		send("PART #a")
		time.Sleep(5 * time.Millisecond)
	}
}

// While the client under test runs its conversation loop, other users join and
// part its channel and send to it, so NAMES/JOIN/PART/PRIVMSG callbacks touch
// the client's state concurrently. Run with -race. The client targets ::1, so
// it only shows up in the channel if it could connect to an IPv6 address.
func TestIRCClientNoRace(t *testing.T) {
	requireIPv6(t)
	targets(t, "::1")

	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	set(t, &listen, func(string, string) (net.Listener, error) { return l, nil })
	set(t, f_ircport, strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
	start(t, ircServer)
	start(t, ircClient)

	var seen atomic.Int32
	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ircPeer(t, addr, fmt.Sprintf("peer%d", i), &seen, done)
		}()
	}

	// keep the churn going long enough for -race to see the callbacks overlap
	// with the conversation loop, and until the client has shown up in #a
	start := time.Now()
	polltest.UntilWithin(t, "the client (connected to ::1) to appear in #a", 30*time.Second, func() bool {
		return seen.Load() > 0 && time.Since(start) > 2*time.Second
	})

	close(done)
	wg.Wait()
}

// The conversation goroutine reads the client's nick while the NICK callback,
// on the connection's read goroutine, changes it. Run with -race.
func TestIRCGetNickConcurrentWithNickCallback(t *testing.T) {
	c := irc.IRC("nick", "user")

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			c.RunCallbacks(&irc.Event{Code: "NICK", Nick: "nick", Arguments: []string{"nick2"}})
		}
	}()
	for i := 0; i < 100; i++ {
		_ = c.GetNick()
	}
	<-done

	if got := c.GetNick(); got != "nick2" {
		t.Fatalf("GetNick() = %q after NICK nick2, want nick2", got)
	}
}

// A 001 with no argument ended the library with a panic, and a NICK with no
// argument removed the nick.
func TestIRCNoNick(t *testing.T) {
	c := irc.IRC("nick", "user")
	for _, args := range [][]string{nil, {""}} {
		c.RunCallbacks(&irc.Event{Code: "001", Arguments: args})
		c.RunCallbacks(&irc.Event{Code: "NICK", Nick: "nick", Arguments: args})
		if got := c.GetNick(); got != "nick" {
			t.Errorf("nick %q after the arguments %q", got, args)
		}
	}
}

// ircScript is the server side of one connection of an IRC client.
type ircScript struct {
	t     *testing.T
	conn  net.Conn
	lines <-chan string
	nick  string
}

// startIRCServer starts a server and returns its port. Each call of the function
// that it returns waits for the next connection.
func startIRCServer(t *testing.T) (string, func() *ircScript) {
	t.Helper()

	ended := make(chan struct{})
	t.Cleanup(func() { close(ended) })
	conns := make(chan net.Conn)
	port, _ := startServer(t, func(ctx context.Context, _ string) {
		l, _ := listen("tcp", "")
		serveConns(ctx, l, func(conn net.Conn) {
			select {
			case conns <- conn:
				<-ctx.Done()
			case <-ctx.Done():
			}
		})
	})

	return port, func() *ircScript {
		t.Helper()

		s := &ircScript{t: t}
		select {
		case s.conn = <-conns:
		case <-time.After(polltestLong):
			t.Fatal("the client does not connect")
		}
		lines := make(chan string, 1000)
		s.lines = lines
		go func() {
			defer close(lines)
			for in := bufio.NewScanner(s.conn); in.Scan(); {
				select {
				case lines <- in.Text():
				case <-ended:
					return
				}
			}
		}()

		return s
	}
}

// startIRCScript starts ircClient. Each call of the function that it returns
// waits for the next connection and registers the client.
func startIRCScript(t *testing.T) func() *ircScript {
	t.Helper()

	port, next := startIRCServer(t)
	set(t, f_ircport, port)
	set(t, &ircWait, time.Millisecond)
	targets(t, "127.0.0.1")
	start(t, ircClient)

	return func() *ircScript {
		t.Helper()

		s := next()
		s.nick = s.wait(`^NICK (\S+)$`)[1]
		s.wait(`^USER `)
		s.send(":s 001 %v :hi", s.nick)
		return s
	}
}

func (s *ircScript) send(format string, a ...any) {
	fmt.Fprintf(s.conn, format+"\r\n", a...)
}

// wait reads lines until one matches re, and returns its submatches.
func (s *ircScript) wait(re string) []string {
	s.t.Helper()

	timeout := time.After(polltestLong)
	for {
		select {
		case line, ok := <-s.lines:
			if !ok {
				s.t.Fatalf("the connection ended before %v", re)
			}
			if m := regexp.MustCompile(re).FindStringSubmatch(line); m != nil {
				return m
			}
		case <-timeout:
			s.t.Fatalf("the client does not send %v", re)
		}
	}
}

// join waits for the JOIN of the client and confirms it.
func (s *ircScript) join() {
	s.t.Helper()

	s.wait(`^JOIN #a$`)
	s.send(":%v!u@h JOIN #a", s.nick)
	s.wait(`^PRIVMSG #a :yo$`)
}

// ERROR, which a server sends before it closes the connection, ended protonuke
// with a panic. The client must connect again.
func TestIRCClientError(t *testing.T) {
	next := startIRCScript(t)

	s := next()
	s.join()
	s.send("ERROR :Closing Link")

	s = next()
	s.join()
	s.conn.Close()

	next().join()
}

// A line from the server that is too short, or has too few arguments, ended
// protonuke with a panic.
func TestIRCClientShortLines(t *testing.T) {
	s := startIRCScript(t)()
	s.join()

	for _, line := range []string{
		":s 353 " + s.nick + " #a",
		":bob!u@h JOIN",
		":" + s.nick + "!u@h JOIN",
		":bob!u@h PRIVMSG",
		":bob!u@h PRIVMSG #a",
		":bob!u@h PART",
		":bob!u@h QUIT",
		":s 433",
		"", "x", "PING", ":s", ":s 001", ":s 437", ":s PONG",
		":" + s.nick + "!u@h NICK",
	} {
		s.send("%v", line)
	}
	s.send("PING :still here")
	s.wait(`^PONG :still here$`)
}

// The first other user of a channel got a neighbor with an empty name, and the
// client then started half of its conversations with an empty message.
func TestIRCClientStartsConversation(t *testing.T) {
	s := startIRCScript(t)()
	s.join()
	s.send(":bob!u@h JOIN #a")

	for range 8 {
		if nick := s.wait(`^PRIVMSG #a :(.*)$`)[1]; nick != "bob" {
			t.Fatalf("the client starts a conversation with %q", nick)
		}
	}
}

// The client starts a conversation with a user, sends its messages only to this
// user, and answers each private message.
func TestIRCClientConversation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "messages")
	if err := os.WriteFile(file, []byte("one two three\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	set(t, f_messages, file)
	set(t, &messages, messages)

	for _, markov := range []bool{true, false} {
		t.Run(fmt.Sprintf("markov_%v", markov), func(t *testing.T) {
			set(t, f_markov, markov)
			s := startIRCScript(t)()
			s.join()

			// without a chain, the client also picks the empty last line
			message := "(one two three|)"
			if markov {
				message = "one two three"
			}
			s.send(":bob!u@h PRIVMSG %v :hello", s.nick)
			s.wait(`^PRIVMSG bob :` + message + `$`)
			s.send(":bob!u@h PRIVMSG %v :hello %v", s.nick, s.nick)
			s.wait(`^PRIVMSG bob :yo$`)

			if !markov {
				s.wait(`^PRIVMSG #a :one two three$`)
				return
			}

			s.send(":s 353 %v = #a :%v carol", s.nick, s.nick)
			s.wait(`^PRIVMSG #a :carol$`)
			s.send(":bob!u@h PRIVMSG #a :yo")
			s.send(":carol!u@h PRIVMSG #a :what")
			s.send(":carol!u@h PRIVMSG #a :yo")
			s.wait(`^PRIVMSG #a :one two three$`)
			s.send(":carol!u@h PRIVMSG #a :more")
			s.wait(`^PRIVMSG #a :one two three$`)
		})
	}
}

// The client greets a user that starts a conversation. A connection that ended
// before the greeting left the client in this conversation for good.
func TestIRCClientAcceptsConversation(t *testing.T) {
	next := startIRCScript(t)
	s := next()
	s.join()
	for range 10 {
		s.send("ERROR :bye\r\n:bob!u@h PRIVMSG #a :%v", s.nick)
		s = next()
		s.join()
	}
	s.send(":bob!u@h PRIVMSG #a :%v", s.nick)
	s.wait(`^PRIVMSG #a :yo$`)
}

// A user that leaves the channel or the server gets no message.
func TestIRCClientUserLeaves(t *testing.T) {
	for name, line := range map[string]string{"PART": ":bob!u@h PART #a", "QUIT": ":bob!u@h QUIT :bye"} {
		t.Run(name, func(t *testing.T) {
			s := startIRCScript(t)()
			s.join()
			s.send(":s 353 %v = #a :bob %v  carol ", s.nick, s.nick) // no empty names
			s.send("%v", line)
			s.send(":dave!u@h PART #a") // a user that the client does not know

			for range 5 {
				if nick := s.wait(`^PRIVMSG #a :(.*)$`)[1]; nick != "carol" {
					t.Fatalf("the client starts a conversation with %q", nick)
				}
			}
		})
	}
}

// The client asks for another nick when its nick is in use.
func TestIRCClientNickInUse(t *testing.T) {
	s := startIRCScript(t)()
	s.send(":s 433 * %v :Nickname is already in use", s.nick)
	s.wait(`^NICK ` + s.nick + `\d+$`)
}

// The client joins a channel one time, and sends nothing to it before the
// server confirms it.
func TestIRCClientJoin(t *testing.T) {
	set(t, f_channels, "#a,#a,#a")

	for _, markov := range []bool{true, false} {
		t.Run(fmt.Sprintf("markov_%v", markov), func(t *testing.T) {
			set(t, f_markov, markov)
			out := logOutput(t)
			s := startIRCScript(t)()
			s.wait(`^JOIN #a$`)

			ticks := strings.Count(out.String(), "tick time")
			polltest.UntilWithin(t, "the client had 10 ticks", polltestLong, func() bool {
				return strings.Count(out.String(), "tick time") > ticks+10
			})
			s.send("PING :x")
			if line := s.wait(`.*`)[0]; line != "PONG :x" {
				t.Errorf("the client sends %q", line)
			}
		})
	}
}

// No line from the server ends the client.
func TestIRCClientRandomLines(t *testing.T) {
	s := startIRCScript(t)()
	s.join()

	n := 0
	rapid.Check(t, func(t *rapid.T) {
		word := rapid.SampledFrom([]string{"#a", "#b", "bob", s.nick, "yo", "=", ":", ":" + s.nick, ":yo bob", ":bob carol ", ":\x01PING\x01", ""})
		source := rapid.SampledFrom([]string{"", ":s ", ":bob!u@h ", ":" + s.nick + "!u@h ", ":!@ "})
		code := rapid.SampledFrom([]string{"001", "353", "433", "437", "JOIN", "PART", "PRIVMSG", "QUIT", "NICK", "PONG", "XXXXX", ""})
		for range rapid.IntRange(1, 5).Draw(t, "lines") {
			line := source.Draw(t, "source") + code.Draw(t, "code") + " " + strings.Join(rapid.SliceOfN(word, 0, 4).Draw(t, "words"), " ")
			s.send("%v", line)
		}

		n++
		s.send("PING :%v", n)
		s.wait(fmt.Sprintf(`^PONG :%v$`, n))
	})
}

// Bug: the server counted each event of its library, also a timer that has no
// client, and not only the lines of its clients.
func TestIRCServerHits(t *testing.T) {
	port, stop := startServer(t, ircServer)
	before := ircReportHits.Load()

	conn, err := net.Dial("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "NICK bob\r\nUSER bob 0 * :bob\r\nPING :x\r\nno end")
	conn.(*net.TCPConn).CloseWrite()
	io.Copy(io.Discard, conn) // the server ends the connection
	stop()

	if got := ircReportHits.Load() - before; got != 3 {
		t.Errorf("%v hits for 3 lines", got)
	}
}

// The two bytes at the end of a line can come in two reads.
func TestIRCConnRead(t *testing.T) {
	const input = "a\r\nb\nc\r\r\n\r\nd\r"
	for name, r := range map[string]io.Reader{"whole": strings.NewReader(input), "bytes": iotest.OneByteReader(strings.NewReader(input))} {
		before := ircReportHits.Load()
		got, err := io.ReadAll(&ircConn{Conn: &scriptConn{in: r}})
		if hits := ircReportHits.Load() - before; string(got) != input || err != nil || hits != 3 {
			t.Errorf("%v: %q, %v, and %v hits, want 3 hits", name, got, err, hits)
		}
	}
}

func TestRandomNone(t *testing.T) {
	set(t, &channels, nil)
	set(t, &messages, nil)
	if got := randomChannel() + randomMessage() + randomFromSlice(nil); got != "" {
		t.Errorf("got %q", got)
	}
}

// A line of the file of -messages had no limit, and goircd reads a very long line
// forever.
func TestRandomMessageLength(t *testing.T) {
	x := strings.Repeat("x", maxMessage)
	for _, tt := range []struct{ message, want string }{
		{x, x},
		{x + "x", x},
		{x[1:] + "\u00e9", x[1:]},
		{x[2:] + "\u20ac", x[2:]},
		{x[3:] + "\U0001f600", x[3:]},
		{x[4:] + "\U0001f600x", x[4:] + "\U0001f600"},
		{strings.Repeat("\x80", 2*maxMessage), strings.Repeat("\x80", maxMessage-4)}, // not UTF-8
	} {
		set(t, &messages, []string{tt.message})
		if got := randomMessage(); got != tt.want {
			t.Errorf("message of %v bytes that ends with %q: got %v bytes that end with %q", len(tt.message), tt.message[len(tt.message)-5:], len(got), got[len(got)-5:])
		}
	}
}

// A client whose connection ended while its queue was full never connected
// again and never stopped.
func TestIRCClientFullQueue(t *testing.T) {
	set(t, &messages, []string{strings.Repeat("x", maxMessage)})
	set(t, f_markov, false)
	set(t, f_mean, 0)

	for name, line := range map[string]string{
		"talk":            "",
		"private message": ":bob!u@h PRIVMSG a :hi\r\n",
		"ping":            "PING :" + strings.Repeat("x", 400) + "\r\n" + strings.Repeat("PING :x\r\n", 45),
	} {
		t.Run(name, func(t *testing.T) {
			next := startIRCScript(t)

			// fill makes the client send until the server, which does not read all
			// of it, blocks the client.
			fill := func(s *ircScript) {
				s.conn.(*net.TCPConn).SetReadBuffer(4096)
				last, since := ircReportHits.Load(), time.Now()
				if line == "" {
					s.join()
				} else {
					go func() {
						for err := error(nil); err == nil; {
							_, err = fmt.Fprint(s.conn, line)
						}
					}()
				}

				sent := false
				polltest.UntilWithin(t, "the client is blocked", polltestLong, func() bool {
					if n := ircReportHits.Load(); n != last {
						sent, last, since = true, n, time.Now()
					}
					return sent && time.Since(since) > 50*time.Millisecond
				})
			}

			s := next()
			fill(s)
			s.conn.Close()

			// the client stops while it is blocked
			fill(next())
		})
	}
}

// The library reports up to 3 errors, and its channel has 2 places.
func TestIRCDisconnect(t *testing.T) {
	port, _ := silentServer(t)
	c := ircConnection(port, func() {})
	if err := c.Reconnect(); err != nil {
		t.Fatal(err)
	}
	c.Error <- errors.New("read")
	c.Error <- errors.New("write")

	polltest.Within(t, "ircDisconnect", func() { ircDisconnect(c) })
}

// ircConnection returns the library with a server on port. It calls hit after
// each line that it wrote.
func ircConnection(port string, hit func()) *irc.Connection {
	c := irc.IRC("nick", "user")
	c.HitCallback(hit)
	c.Server = net.JoinHostPort("127.0.0.1", port)

	return c
}

// A send waited for good after the end of its connection, and raced with the
// start of the next one.
func TestIRCSendEnds(t *testing.T) {
	var written atomic.Int32
	port, next := startIRCServer(t)
	c := ircConnection(port, func() { written.Add(1) })
	c.PingFreq = time.Millisecond
	send := func() {
		for range 3 {
			c.Join("#a")
			c.Part("#a")
			c.Notice("bob", "x")
			c.Action("bob", "x")
			c.Privmsg("bob", "x")
			c.Kick("bob", "#a", "x")
			c.MultiKick([]string{"bob"}, "#a", "x")
			c.Nick("nick")
			c.SendRaw("x")
		}
	}
	polltest.Within(t, "a send before the first connection", send)

	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				send()
			}
		}
	}()

	for range 5 {
		before := written.Load()
		if err := c.Reconnect(); err != nil {
			t.Fatal(err)
		}
		polltest.Until(t, "the library writes", func() bool { return written.Load() > before+50 })
		next().conn.Close()
		polltest.Within(t, "the error of the library", func() { <-c.ErrorChan() })
		polltest.Within(t, "a send after the end of the connection", send)
		polltest.Within(t, "ircDisconnect", func() { ircDisconnect(c) })
	}
	close(stop)
	polltest.Within(t, "the other sends", func() { <-stopped })
}

// The lines of a connection that ended do not go to the next one.
func TestIRCOldQueue(t *testing.T) {
	port, next := startIRCServer(t)
	held := make(chan struct{})
	c := ircConnection(port, func() { <-held })
	if err := c.Reconnect(); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		c.SendRaw("OLD")
	}
	next().conn.Close()
	polltest.Within(t, "the error of the library", func() { <-c.ErrorChan() })
	close(held)
	polltest.Within(t, "ircDisconnect", func() { ircDisconnect(c) })

	if err := c.Reconnect(); err != nil {
		t.Fatal(err)
	}
	c.SendRaw("NEW")
	if got := next().wait(`^(OLD|NEW)$`)[1]; got != "NEW" {
		t.Error("the next server got a line of the old connection")
	}
	polltest.Within(t, "ircDisconnect", func() { ircDisconnect(c) })
}

// A send also waited for good after a write that failed, while the server kept
// the connection open.
func TestIRCSendAfterTimeout(t *testing.T) {
	port, _ := startServer(t, func(ctx context.Context, _ string) {
		l, _ := listen("tcp", "")
		serveConns(ctx, l, func(net.Conn) { <-ctx.Done() })
	})
	c := ircConnection(port, func() {})
	c.Timeout = 500 * time.Millisecond
	if err := c.Reconnect(); err != nil {
		t.Fatal(err)
	}

	line := strings.Repeat("x", 1<<20) // 40 lines are more than the buffers of the system hold
	polltest.Within(t, "the sends", func() {
		for range 40 {
			c.SendRaw(line)
		}
	})
	polltest.Within(t, "ircDisconnect", func() { ircDisconnect(c) })
}

// An ERROR line, or Disconnect, ended Loop with a panic.
func TestIRCLoop(t *testing.T) {
	port, next := startIRCServer(t)
	c := ircConnection(port, func() {})
	if err := c.Reconnect(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		c.Loop()
	}()

	next().send("ERROR :bye")
	s := next()
	s.wait(`^USER `)
	c.Quit()
	s.wait(`^QUIT$`)
	s.conn.Close()
	polltest.Within(t, "the loop", func() { <-ended })
}

// ircSASL starts the login of the library with SASL. It returns the server
// after its first line, and the result of the login.
func ircSASL(t *testing.T, hit func()) (*irc.Connection, *ircScript, <-chan error) {
	t.Helper()

	port, next := startIRCServer(t)
	c := ircConnection(port, hit)
	c.UseSASL = true
	connected := make(chan error, 1)
	go func() { connected <- c.Reconnect() }()
	s := next()
	s.wait(`^CAP LS$`)

	return c, s, connected
}

// The library waited for good with its NICK when the queue was full and the
// connection ended during the login.
func TestIRCConnectEnds(t *testing.T) {
	held := make(chan struct{})
	c, s, connected := ircSASL(t, func() { <-held })

	// The library writes no more lines. CAP REQ, the replies to PING, and the
	// reply to 903 fill the queue, and 903 lets the login go on with NICK.
	s.send("%v:s 903", strings.Repeat("PING :x\r\n", 8))
	s.conn.Close()
	polltest.Within(t, "the login", func() {
		if err := <-connected; err != nil {
			t.Error(err)
		}
	})

	close(held)
	polltest.Within(t, "ircDisconnect", func() { ircDisconnect(c) })
}

// An SASL error with too few arguments ended the library with a panic.
func TestIRCSASLError(t *testing.T) {
	for _, code := range []string{"901", "902", "904"} {
		t.Run(code, func(t *testing.T) {
			c, s, connected := ircSASL(t, func() {})
			s.send(":s %v\r\n:s %[1]v nick\r\n:s %[1]v nick :no", code)
			polltest.Within(t, "the login", func() {
				if err := <-connected; err == nil || err.Error() != "no" {
					t.Errorf("error = %v, want the text of the server", err)
				}
			})
			polltest.Within(t, "ircDisconnect", func() { ircDisconnect(c) })
		})
	}
}

// The library held its lock while the NICK after a ping waited for a place in
// the queue.
func TestIRCPingWaits(t *testing.T) {
	port, next := startIRCServer(t)
	held := make(chan struct{})
	c := ircConnection(port, func() { <-held })
	c.PingFreq = 5 * time.Millisecond
	if err := c.Reconnect(); err != nil {
		t.Fatal(err)
	}

	// The library writes no more lines. It loses its nick before each ping, so
	// PING and NICK fill the queue.
	polltest.Within(t, "a callback that needs the lock", func() {
		for range 100 {
			c.RunCallbacks(&irc.Event{Code: "NICK", Nick: "nick", Arguments: []string{"other"}})
			time.Sleep(time.Millisecond)
		}
	})

	close(held)
	s := next()
	s.wait(`^USER `)
	s.wait(`^PING \d+$`)
	s.wait(`^NICK nick$`)
	polltest.Within(t, "ircDisconnect", func() { ircDisconnect(c) })
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The client ends after its conversation goroutine.
func TestIRCClientStopWaits(t *testing.T) {
	port, _ := startServer(t, ircServer)
	set(t, f_ircport, port)
	targets(t, "127.0.0.1")

	// the log holds the conversation goroutine
	talks, release := make(chan struct{}), make(chan struct{})
	log.AddLogger("hold", writerFunc(func(p []byte) (int, error) {
		if bytes.Contains(p, []byte("joining channel")) {
			close(talks)
			<-release
		}
		return len(p), nil
	}), log.DEBUG, false)
	defer log.DelLogger("hold")

	stop := start(t, ircClient)
	polltest.Within(t, "the login of the client", func() { <-talks })

	var released atomic.Bool
	time.AfterFunc(50*time.Millisecond, func() {
		released.Store(true)
		close(release)
	})
	stop()
	if !released.Load() {
		t.Error("the client ends before its conversation goroutine")
	}
}

// The client waits before it connects again, and 60 times longer after a lost
// connection and a failed try.
func TestIRCClientWait(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	set(t, f_ircport, port)
	set(t, &ircWait, 10*time.Millisecond)
	targets(t, "127.0.0.1")
	out := logOutput(t)
	start(t, ircClient)

	accept := func() net.Conn {
		t.Helper()
		l.(*net.TCPListener).SetDeadline(time.Now().Add(polltestLong))
		conn, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}

	conn := accept()
	before := time.Now()
	conn.Close()
	conn = accept()
	if d := time.Since(before); d < ircWait {
		t.Errorf("the client connects again after %v, want %v", d, ircWait)
	}

	l.Close()
	before = time.Now()
	conn.Close()
	polltest.UntilWithin(t, "the client fails 2 times", polltestLong, func() bool {
		return strings.Count(out.String(), "connection refused") >= 2
	})
	if d := time.Since(before); d < 61*ircWait {
		t.Errorf("the client fails 2 times after %v, want %v", d, 61*ircWait)
	}
}
