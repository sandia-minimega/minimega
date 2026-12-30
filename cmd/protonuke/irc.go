// Copyright (2016) Sandia Corporation.
// Under the terms of Contract DE-AC04-94AL85000 with Sandia Corporation,
// the U.S. Government retains certain rights in this software.

package main

import (
	"context"
	"io/ioutil"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"

	goircd "github.com/stargrave/goircd"
	irc "github.com/thoj/go-ircevent"
)

const (
	greeting         = "yo"
	pairQuitTime     = 60
	convoWaitTimeMin = 5
	convoWaitTimeMax = 30
)

// ircWait is the delay before the next connection try. Once the client has
// connected, a failed try waits 60 times as long.
var ircWait = time.Second

var (
	channels []string

	messages = defaultMessages
	nicks    = defaultNicks

	usersLock   sync.Mutex
	channelLock sync.Mutex
	pairLock    sync.Mutex
)

type Conversation struct {
	nick      string
	channel   string
	isPaired  bool
	isWaiting bool
	counter   int
}

func updateIRCHitCount() {
	ircReportHits.Add(1)
}

func ircClient(ctx context.Context, _ string) {
	t := NewEventTicker(*f_mean, *f_stddev, *f_min, *f_max)
	log.Debugln("ircClient")
	rand.Seed(time.Now().UnixNano())

	// handle passed flags
	port := *f_ircport
	channels = strings.Split(*f_channels, ",")
	if *f_messages != "" {
		data, err := ioutil.ReadFile(*f_messages)
		if err != nil {
			log.Fatal("Unable to read file %v: %v", *f_messages, err)
		}
		messages = strings.Split(strings.Replace(string(data), "\r", "", -1), "\n")
	}
	chain := NewChain()
	if *f_markov {
		chain.Build(messages)
	}

	host, original := randomHost()
	nick := randomNick()
	client := irc.IRC(nick, nick)
	client.HitCallback(updateIRCHitCount)
	client.Server = net.JoinHostPort(host, port)

	// generate list of channels to join
	n := 1
	userChannels := []string{}
	if len(channels) > 1 {
		n += rand.Intn(len(channels) - 1)
	}
	if len(channels) > 0 {
		for i := 0; i < n; i++ {
			channel := randomChannel()
			found := false
			for _, item := range userChannels {
				if item == channel {
					found = true
					break
				}
			}
			if !found {
				userChannels = append(userChannels, channel)
			}
		}
	}
	joinedChannels := []string{}
	channelUsers := make(map[string]string)
	pair := Conversation{"", "", false, false, 0}

	// joinedChannels is guarded by channelLock, pair by pairLock
	randomJoinedChannel := func() (string, bool) {
		channelLock.Lock()
		defer channelLock.Unlock()
		if len(joinedChannels) == 0 {
			return "", false
		}
		return randomFromSlice(joinedChannels), true
	}

	// link is done when the connection to the server ends. The connect loop
	// below sets it while no library goroutine runs.
	var link context.Context
	var unlink context.CancelFunc
	var talks sync.WaitGroup

	// on is AddCallback, but drops an event with fewer than args arguments
	on := func(code string, args int, callback func(*irc.Event)) {
		client.AddCallback(code, func(event *irc.Event) {
			if len(event.Arguments) < args {
				log.Debug("[nick %v] invalid line from the server: %v", client.GetNick(), event.Raw)
				return
			}
			callback(event)
		})
	}

	// create callbacks

	// ERROR ends the connection. The connect loop below disconnects, in place
	// of the library's callback.
	client.ClearCallback("ERROR")
	client.AddCallback("ERROR", func(event *irc.Event) {
		log.Debug("[nick %v] error from the server: %v", client.GetNick(), event.Message())
		unlink()
	})

	// 001: RPL_WELCOME "Welcome to the Internet Relay Network <nick>!<user>@<host>"
	client.AddCallback("001", func(event *irc.Event) {
		// do irc communication on a separate thread (not main thread)
		talks.Add(1)
		go func(link context.Context) {
			defer talks.Done()

			// join channels
			for i := 0; i < len(userChannels); i++ {
				if !t.Tick(link) {
					return
				}
				log.Debug("[nick %v] joining channel %v on host %v", client.GetNick(), userChannels[i], host)
				client.Join(userChannels[i])
			}

			// have some nice conversations
			if *f_markov {
				// use markov chain
				for t.Tick(link) {
					channel, ok := randomJoinedChannel()
					if !ok {
						// wait until nick is in a channel
						continue
					}

					pairLock.Lock()
					idle := false
					if pair.isWaiting {
						pair.counter++
						if pair.counter > pairQuitTime {
							// nick did not reply, give up and reset conversation flags
							pair.nick = ""
							pair.channel = ""
							pair.isWaiting = false
							pair.isPaired = false
							pair.counter = 0
						}
					} else if !pair.isPaired {
						idle = true
					}
					pairLock.Unlock()

					if idle {
						// idle for a bit before starting a new conversation
						wait := rand.Intn(convoWaitTimeMax-convoWaitTimeMin) + convoWaitTimeMin
						for i := 0; i < wait; i++ {
							if !t.Tick(link) {
								return
							}
						}

						// get random channel and user
						channel, _ = randomJoinedChannel()

						usersLock.Lock()
						users := channelUsers[channel]
						usersLock.Unlock()

						// check if channel is empty
						if len(users) > 0 {
							nick := randomFromSlice(strings.Split(users, " "))

							// set conversation flags
							pairLock.Lock()
							pair.isWaiting = true
							pair.nick = nick
							pair.channel = channel
							pairLock.Unlock()

							// ping user
							log.Debug("[nick %v] Sending PRIVMSG to %v: %v", client.GetNick(), channel, nick)
							client.Privmsg(channel, nick)
						}
					}
				}
			} else {
				// random
				for t.Tick(link) {
					to, ok := randomJoinedChannel()
					if !ok {
						// wait until nick is in a channel
						continue
					}

					message := randomMessage()
					log.Debug("[nick %v] Sending PRIVMSG to %v: %v", client.GetNick(), to, message)
					client.Privmsg(to, message)
				}
			}
		}(link)
	})

	// 353: RPL_NAMREPLY "= <channel> :<names>"
	on("353", 4, func(event *irc.Event) {
		// add users to channel mapping
		usersLock.Lock()
		defer usersLock.Unlock()

		nicks := strings.Fields(event.Message())
		channel := event.Arguments[2]

		me := client.GetNick()
		for i, n := range nicks {
			if n == me {
				nicks = append(nicks[:i], nicks[i+1:]...)
				break
			}
		}
		channelUsers[channel] = strings.Join(nicks, " ")
	})

	// 433: ERR_NICKNAMEINUSE "<nick> :Nickname is already in use"
	client.AddCallback("433", func(event *irc.Event) {
		// Note:  removed 433 callback from go-ircevent where go-ircevent will receive
		//        the callback first and append underscores to the name instead

		// append random number to nick
		newNick := nick + strconv.Itoa(rand.Intn(1000000))
		log.Debug("[nick %v] Switching nick to %v", client.GetNick(), newNick)
		client.Nick(newNick)
	})

	// JOIN occurs after you successfully join a channel
	on("JOIN", 1, func(event *irc.Event) {
		if event.Nick == client.GetNick() {
			// if self, add channel to list of joined channels
			channelLock.Lock()
			defer channelLock.Unlock()

			// add channel to joined channel slice
			joinedChannels = append(joinedChannels, event.Arguments[0])

			// send greeting to channel
			log.Debug("[nick %v] Sending PRIVMSG to %v: %v", client.GetNick(), event.Arguments[0], greeting)
			client.Privmsg(event.Arguments[0], greeting)
		} else {
			// else add nick to users in channel
			usersLock.Lock()
			defer usersLock.Unlock()

			nick := event.Nick
			channel := event.Arguments[0]

			nicks := strings.Fields(channelUsers[channel])
			nicks = append(nicks, nick)
			channelUsers[channel] = strings.Join(nicks, " ")
		}
	})

	// PRIVMSG handles both private and channel messages
	on("PRIVMSG", 2, func(event *irc.Event) {
		if strings.HasPrefix(event.Arguments[0], "#") {
			// channel message
			pairLock.Lock()
			defer pairLock.Unlock()

			channel := event.Arguments[0]
			message := event.Message()
			log.Debug("[nick %v] Received PRIVMSG in channel %v from %v: %v", client.GetNick(), channel, event.Nick, message)

			if pair.isWaiting && (pair.nick == event.Nick) {
				if !pair.isPaired {
					// either paired nick confirmed the conversation with us or ignored it
					if strings.Contains(message, greeting) {
						pair.isPaired = true
						pair.isWaiting = false
						pair.counter = 0
						if !t.Tick(link) {
							return
						}

						if *f_markov {
							message = chain.Generate()
						} else {
							message = randomMessage()
						}

						log.Debug("[nick %v] Sending PRIVMSG to %v: %v", client.GetNick(), channel, message)
						client.Privmsg(channel, message)
						pair.isWaiting = true
					}
				} else {
					// already paired with nick, so respond
					pair.isPaired = true
					pair.isWaiting = false
					pair.counter = 0
					if !t.Tick(link) {
						return
					}

					if *f_markov {
						message = chain.Generate()
					} else {
						message = randomMessage()
					}

					log.Debug("[nick %v] Sending PRIVMSG to %v: %v", client.GetNick(), channel, message)
					client.Privmsg(channel, message)
					pair.isWaiting = true
				}
			} else if strings.HasPrefix(message, client.GetNick()) && (!pair.isWaiting && !pair.isPaired) {
				// another nick has requested a conversation, accept
				pair.isPaired = true
				pair.isWaiting = false
				pair.counter = 0
				if !t.Tick(link) {
					return
				}

				log.Debug("[nick %v] Sending PRIVMSG to %v: %v", client.GetNick(), channel, greeting)
				client.Privmsg(channel, greeting)
				pair.isWaiting = true
			}
		} else {
			// private message, don't consider as a pair/conversation
			log.Debug("[nick %v] Received PRIVMSG from %v: %v", client.GetNick(), event.Nick, event.Message())

			if strings.Contains(event.Message(), client.GetNick()) {
				// reply to highlight with greeting
				log.Debug("[nick %v] Sending PRIVMSG to %v: %v", client.GetNick(), event.Nick, greeting)
				client.Privmsg(event.Nick, greeting)
			} else {
				// otherwise, create a new message
				if *f_markov {
					message := chain.Generate()
					log.Debug("[nick %v] Sending PRIVMSG to %v: %v", client.GetNick(), event.Nick, message)
					client.Privmsg(event.Nick, message)
				} else {
					message := randomMessage()
					log.Debug("[nick %v] Sending PRIVMSG to %v: %v", client.GetNick(), event.Nick, message)
					client.Privmsg(event.Nick, message)
				}
			}
		}
	})

	// PART occurs when someone leaves the channel
	on("PART", 1, func(event *irc.Event) {
		// remove the user from channel
		usersLock.Lock()
		defer usersLock.Unlock()

		nick := event.Nick
		channel := event.Arguments[0]
		nicks := strings.Split(channelUsers[channel], " ")
		for i, n := range nicks {
			if n == nick {
				nicks := append(nicks[:i], nicks[i+1:]...)
				channelUsers[channel] = strings.Join(nicks, " ")
				break
			}
		}
	})

	// QUIT occurs when someone leaves the server
	client.AddCallback("QUIT", func(event *irc.Event) {
		// remove the user from all channels
		usersLock.Lock()
		defer usersLock.Unlock()

		nick := event.Nick
		for channel, v := range channelUsers {
			nicks := strings.Split(v, " ")
			for i, n := range nicks {
				if n == nick {
					nicks = append(nicks[:i], nicks[i+1:]...)
					channelUsers[channel] = strings.Join(nicks, " ")
					break
				}
			}
		}
	})

	// connect
	log.Debug("[nick %v] connecting to irc host %v from %v", client.GetNick(), host, original)
	wait := ircWait
	for {
		link, unlink = context.WithCancel(ctx)

		if err := client.Reconnect(); err != nil {
			unlink()
			log.Error("%v", err)
			if !sleep(ctx, wait) {
				return
			}
			continue
		}
		wait = 60 * ircWait

		select {
		case err := <-client.ErrorChan():
			log.Debug("[nick %v] disconnected: %v", client.GetNick(), err)
		case <-link.Done():
		}

		unlink()
		ircDisconnect(client)
		talks.Wait()

		pairLock.Lock()
		pair = Conversation{}
		pairLock.Unlock()

		if !sleep(ctx, ircWait) {
			return
		}
	}
}

// ircDisconnect closes the connection and waits for the library goroutines,
// which can block on the error channel.
func ircDisconnect(client *irc.Connection) {
	errs := client.ErrorChan()
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Disconnect()
		client.Wait()
	}()

	for {
		select {
		case <-errs:
		case <-done:
			return
		}
	}
}

// ircDaemon starts goircd, which cannot be stopped and keeps its rooms and
// clients in globals: it starts once and runs until the process exits.
var ircDaemon = sync.OnceValue(func() chan goircd.ClientEvent {
	goircd.HitCallback(func() {}) // ircConn counts the lines
	goircd.SetSettings(goircd.Settings{Hostname: "localhost"})

	events := make(chan goircd.ClientEvent)

	// Dummy logger (iterated for goircd)
	go func() {
		for _ = range goircd.LogSink {
		}
	}()

	// Dummy statekeeper (iterated for goircd)
	go func() {
		for _ = range goircd.StateSink {
		}
	}()

	go goircd.Processor(events, make(chan struct{}))

	return events
})

// ircConn is a server connection that counts the lines of its client.
type ircConn struct {
	net.Conn
	cr bool // the last byte was a carriage return
}

func (c *ircConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	for _, b := range p[:n] {
		if c.cr && b == '\n' {
			updateIRCHitCount()
		}
		c.cr = b == '\r'
	}

	return n, err
}

func ircServer(ctx context.Context, _ string) {
	events := ircDaemon()

	// setup listener
	bind := ":" + *f_ircport
	listener, err := listen("tcp", bind)
	if err != nil {
		log.Fatal("Cannot listen on %s: %v", bind, err)
	}
	log.Debug("Server listening on %v", bind)

	serveConns(ctx, listener, func(conn net.Conn) {
		goircd.NewClient(&ircConn{Conn: conn}).Processor(events)
	})
}

func randomFromSlice(slice []string) string {
	if len(slice) < 1 {
		return ""
	}
	return slice[rand.Intn(len(slice))]
}

func randomNick() string {
	return nicks[rand.Intn(len(nicks))]
}

func randomChannel() string {
	if len(channels) < 1 {
		return ""
	}
	return channels[rand.Intn(len(channels))]
}

// randomMessage returns one of the messages, cut to maxMessage bytes.
func randomMessage() string {
	if len(messages) < 1 {
		return ""
	}
	message := messages[rand.Intn(len(messages))]
	if len(message) <= maxMessage {
		return message
	}

	// do not cut inside a UTF-8 character
	end := maxMessage
	for end > maxMessage-utf8.UTFMax && !utf8.RuneStart(message[end]) {
		end--
	}
	return message[:end]
}
