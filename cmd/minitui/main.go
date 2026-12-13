// minitui is a terminal UI for minimega.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
)

var f_base = flag.String("base", "/tmp/minimega", "base path for minimega data")

// tabs are placeholders, screens are added by later tasks.
var tabs = []string{"cc clients", "exec", "logs", "files", "vm"}

type model struct {
	tab                int
	ns, filter, prefix string
	status             string
	run                func(cmd string) error // nil when not connected
}

// clearedMsg reports the result of the clear-filter key.
type clearedMsg struct{ err error }

func newModel(mm *miniclient.Conn, dialErr error) model {
	m := model{ns: "-", filter: "-", prefix: "-", status: "connected"}
	if dialErr != nil {
		m.status = "not connected: " + dialErr.Error()
		return m
	}
	m.run = func(cmd string) error {
		var err error
		// drain all responses: Run holds the conn lock until its channel closes
		for r := range mm.Run(cmd) {
			if e := r.Resp.Error(); e != "" && err == nil {
				err = fmt.Errorf("%s", e)
			}
		}
		if err != nil {
			return err
		}
		return mm.Error()
	}
	return m
}

func (m model) Init() tea.Cmd { return nil }

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch k := msg.String(); k {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "tab", "right":
			m.tab = (m.tab + 1) % len(tabs)
		case "shift+tab", "left":
			m.tab = (m.tab + len(tabs) - 1) % len(tabs)
		case "1", "2", "3", "4", "5":
			m.tab = int(k[0] - '1')
		case "esc": // clear cc filter and cc prefix
			if m.run == nil {
				m.status = "cannot clear: not connected"
				break
			}
			run := m.run
			return m, func() tea.Msg {
				if err := run("clear cc filter"); err != nil {
					return clearedMsg{err}
				}
				return clearedMsg{run("clear cc prefix")}
			}
		}
	case clearedMsg:
		if msg.err != nil {
			m.status = "clear failed: " + msg.err.Error()
		} else {
			m.filter, m.prefix, m.status = "-", "-", "cleared cc filter and prefix"
		}
	}
	return m, nil
}

func (m model) View() string {
	var b strings.Builder
	for i, t := range tabs {
		if i == m.tab {
			t = "[" + t + "]"
		} else {
			t = " " + t + " "
		}
		b.WriteString(t)
	}
	fmt.Fprintf(&b, "\n\n\nns: %s | cc filter: %s | cc prefix: %s\n%s", m.ns, m.filter, m.prefix, m.status)
	return b.String()
}

func main() {
	flag.Parse()

	// A failed dial is not fatal: the UI shows it in the status bar.
	mm, err := miniclient.Dial(*f_base)
	if _, err := tea.NewProgram(newModel(mm, err), tea.WithAltScreen()).Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
