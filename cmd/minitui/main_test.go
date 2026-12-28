package main

import (
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

func key(m model, s string) (model, tea.Cmd) {
	var k tea.KeyMsg
	switch s {
	case "tab":
		k = tea.KeyMsg{Type: tea.KeyTab}
	case "shift+tab":
		k = tea.KeyMsg{Type: tea.KeyShiftTab}
	case "esc":
		k = tea.KeyMsg{Type: tea.KeyEsc}
	default:
		k = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
	}
	nm, c := m.Update(k)
	return nm.(model), c
}

func TestTabs(t *testing.T) {
	m := newModel(nil, errors.New("x"))
	m, _ = key(m, "tab")
	if m.tab != 1 {
		t.Fatalf("tab=%d", m.tab)
	}
	m, _ = key(m, "shift+tab")
	m, _ = key(m, "shift+tab")
	if m.tab != len(tabs)-1 {
		t.Fatalf("wrap back: %d", m.tab)
	}
	m, _ = key(m, "tab")
	if m.tab != 0 {
		t.Fatalf("wrap fwd: %d", m.tab)
	}
	m, _ = key(m, "3")
	if m.tab != 2 {
		t.Fatalf("direct: %d", m.tab)
	}
}

func TestQuit(t *testing.T) {
	_, c := key(newModel(nil, errors.New("x")), "q")
	if c == nil || c() != tea.Quit() {
		t.Fatal("q should quit")
	}
}

func TestDialFailure(t *testing.T) {
	m := newModel(nil, errors.New("no socket"))
	if !strings.Contains(m.View(), "not connected: no socket") {
		t.Fatal(m.View())
	}
	m, c := key(m, "esc")
	if c != nil || !strings.Contains(m.status, "not connected") {
		t.Fatalf("clear while disconnected: %q", m.status)
	}
}

func TestClear(t *testing.T) {
	var ran []string
	var fail string
	m := newModel(nil, nil)
	m.run = func(cmd string) error {
		ran = append(ran, cmd)
		if cmd == fail {
			return errors.New("boom")
		}
		return nil
	}
	m.filter, m.prefix = "a=b", "p"

	_, c := key(m, "esc")
	nm, _ := m.Update(c())
	m = nm.(model)
	if strings.Join(ran, ",") != "clear cc filter,clear cc prefix" || m.filter != "-" || m.prefix != "-" {
		t.Fatalf("ran=%v m=%+v", ran, m)
	}
	if !strings.Contains(m.View(), "ns: - | cc filter: - | cc prefix: -") {
		t.Fatal(m.View())
	}

	// filter clear fails: prefix is not attempted
	ran, fail = nil, "clear cc filter"
	m.filter = "a=b"
	_, c = key(m, "esc")
	nm, _ = m.Update(c())
	m = nm.(model)
	if len(ran) != 1 || m.filter != "a=b" || m.status != "clear failed: boom" {
		t.Fatalf("ran=%v m=%+v", ran, m)
	}

	// prefix clear fails
	ran, fail = nil, "clear cc prefix"
	_, c = key(m, "esc")
	nm, _ = m.Update(c())
	if nm.(model).status != "clear failed: boom" || len(ran) != 2 {
		t.Fatalf("ran=%v m=%+v", ran, nm)
	}
}

func TestViewActiveTab(t *testing.T) {
	m := newModel(nil, nil)
	m.tab = 1
	v := m.View()
	if !strings.Contains(v, "[exec]") || strings.Contains(v, "[cc clients]") || !strings.Contains(v, "connected") {
		t.Fatal(v)
	}
}

// fake minimega socket: answers every command with the given error text.
func TestRunOverSocket(t *testing.T) {
	for _, errText := range []string{"", "bad"} {
		dir := t.TempDir()
		l, err := net.Listen("unix", filepath.Join(dir, "minimega"))
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		go func() {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			dec, enc := json.NewDecoder(c), json.NewEncoder(c)
			for {
				var req miniclient.Request
				if dec.Decode(&req) != nil {
					return
				}
				// an error reply with more to come, then the final reply
				enc.Encode(miniclient.Response{Resp: minicli.Responses{{Error: errText}}, More: true})
				enc.Encode(miniclient.Response{Resp: minicli.Responses{{}}})
			}
		}()

		mm, err := miniclient.Dial(dir)
		if err != nil {
			t.Fatal(err)
		}
		run := newModel(mm, nil).run
		// a second run deadlocks if the first left responses unread
		for i := 0; i < 2; i++ {
			done := make(chan error, 1)
			go func() { done <- run("clear cc filter") }()
			select {
			case err = <-done:
			case <-time.After(5 * time.Second):
				t.Fatalf("errText=%q run %d hung", errText, i)
			}
			if (err != nil) != (errText != "") {
				t.Fatalf("errText=%q err=%v", errText, err)
			}
		}
		mm.Close()
	}
}
