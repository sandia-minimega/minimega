// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"io/ioutil"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/ron"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// filter applies to the commands of every client of the command socket.
var filter atomic.Pointer[ron.Filter]

// checkpointInterval is how often checkpoint looks for new check-ins.
var checkpointInterval = 10 * time.Second

// wrapCLI wraps handlers that return a single response. This greatly reduces
// boilerplate code with minicli handlers.
func wrapCLI(fn func(*minicli.Command, *minicli.Response) error) minicli.CLIFunc {
	return func(c *minicli.Command, respChan chan<- minicli.Responses) {
		resp := &minicli.Response{Host: hostname}
		if err := fn(c, resp); err != nil {
			resp.Error = err.Error()
		}
		respChan <- minicli.Responses{resp}
	}
}

var cliHandlers = []minicli.Handler{
	{
		HelpShort: "list clients",
		Patterns: []string{
			"clients",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			resp.Header = []string{
				"UUID", "arch", "OS", "hostname", "IPs", "MACs",
			}

			for _, client := range rond.GetClients() {
				row := []string{
					client.UUID,
					client.Arch,
					client.OS,
					client.Hostname,
					fmt.Sprintf("%v", client.IPs),
					fmt.Sprintf("%v", client.MACs),
				}

				resp.Tabular = append(resp.Tabular, row)
			}

			return nil
		}),
	},
	{
		HelpShort: "set filter for subsequent commands",
		Patterns: []string{
			"filter [filter]",
			"<clear,> filter",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			arg := c.StringArgs["filter"]

			if c.BoolArgs["clear"] {
				filter.Store(nil)
			} else if arg == "" {
				resp.Response = fmt.Sprintf("%#v", filter.Load())
			} else if f, err := parseFilter(arg); err != nil {
				return err
			} else {
				filter.Store(f)
			}

			return nil
		}),
	},
	{
		HelpShort: "run a command",
		Patterns: []string{
			"<exec,> <command>...",
			"<bg,> <command>...",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			rond.NewCommand(&ron.Command{
				Command:    c.ListArgs["command"],
				Filter:     filter.Load(),
				Background: c.BoolArgs["bg"],
			})

			return nil
		}),
	},
	{
		HelpShort: "run a command once",
		Patterns: []string{
			"<exec-once,> <command>...",
			"<bg-once,> <command>...",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			rond.NewCommand(&ron.Command{
				Command:    c.ListArgs["command"],
				Filter:     filter.Load(),
				Background: c.BoolArgs["bg-once"],
				Once:       true,
			})

			return nil
		}),
	},
	{
		HelpShort: "list processes",
		Patterns: []string{
			"processes",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			resp.Header = []string{
				"UUID", "pid", "command",
			}

			for _, client := range rond.GetClients() {
				for _, proc := range client.Processes {
					row := []string{
						client.UUID,
						strconv.Itoa(proc.PID),
						fmt.Sprintf("%v", proc.Command),
					}

					resp.Tabular = append(resp.Tabular, row)
				}
			}

			return nil
		}),
	},
	{
		HelpShort: "kill PID",
		Patterns: []string{
			"kill <PID>",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			pid, err := strconv.Atoi(c.StringArgs["PID"])
			if err != nil {
				return err
			}
			if pid == 0 || pid < -1 {
				return fmt.Errorf("invalid PID: `%v`", pid)
			}

			rond.NewCommand(&ron.Command{
				PID:    pid,
				Filter: filter.Load(),
			})

			return nil
		}),
	},
	{
		HelpShort: "kill by name",
		Patterns: []string{
			"killall <name>",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			if c.StringArgs["name"] == "" {
				return errors.New("empty process name")
			}

			rond.NewCommand(&ron.Command{
				KillAll: c.StringArgs["name"],
				Filter:  filter.Load(),
			})

			return nil
		}),
	},
	{
		HelpShort: "send files",
		HelpLong: `
Send one or more files. Supports globs such as:

	send foo*
`,
		Patterns: []string{
			"send <file>",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			cmd := &ron.Command{
				Filter: filter.Load(),
			}

			arg := c.StringArgs["file"]
			if !filepath.IsAbs(arg) {
				arg = filepath.Join(*f_path, arg)
			}
			arg = filepath.Clean(arg)

			if rel, err := filepath.Rel(*f_path, arg); err != nil || !filepath.IsLocal(rel) {
				return fmt.Errorf("can only send files from %v", *f_path)
			}

			files, err := filepath.Glob(arg)
			if err != nil || len(files) == 0 {
				return fmt.Errorf("non-existent files %v", arg)
			}

			for _, f := range files {
				file, err := filepath.Rel(*f_path, f)
				if err != nil {
					return fmt.Errorf("unable to determine relative path to %v: %v", f, err)
				}

				cmd.FilesSend = append(cmd.FilesSend, file)
			}

			rond.NewCommand(cmd)
			return nil
		}),
	},
	{
		HelpShort: "get files",
		Patterns: []string{
			"recv <file>",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			cmd := &ron.Command{
				Filter: filter.Load(),
			}
			cmd.FilesRecv = append(cmd.FilesRecv, c.StringArgs["file"])

			rond.NewCommand(cmd)

			return nil
		}),
	},
	{
		HelpShort: "list commands",
		Patterns: []string{
			"commands",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			resp.Header = []string{
				"id", "command", "responses", "background", "once", "sent",
				"received", "filter",
			}

			commands := rond.GetCommands()

			for _, id := range slices.Sorted(maps.Keys(commands)) {
				v := commands[id]

				row := []string{
					strconv.Itoa(v.ID),
					fmt.Sprintf("%v", v.Command),
					strconv.Itoa(len(v.CheckedIn)),
					strconv.FormatBool(v.Background),
					strconv.FormatBool(v.Once),
					fmt.Sprintf("%v", v.FilesSend),
					fmt.Sprintf("%v", v.FilesRecv),
					fmt.Sprintf("%v", v.Filter),
				}

				resp.Tabular = append(resp.Tabular, row)
			}

			return nil
		}),
	},
	{
		HelpShort: "clear commands",
		Patterns: []string{
			"clear commands",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			rond.ClearCommands()
			return nil
		}),
	},
	{
		HelpShort: "wait sends a no-op command and waits for all clients to check in",
		Patterns: []string{
			"checkpoint",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			clients := slices.Sorted(maps.Keys(rond.GetClients()))

			// echo -n is pretty close to a no-op...
			cmd := &ron.Command{
				Command: []string{"echo", "-n"},
			}
			id := rond.NewCommand(cmd)

			for {
				log.Info("waiting for clients to check in for command %v", id)

				// "clear commands" restarts the IDs, so compare the serial
				c := rond.GetCommand(id)
				if c == nil || c.Serial != cmd.Serial {
					return fmt.Errorf("command %v was cleared", id)
				}

				waiting := false
				var gone []string
				for _, uuid := range clients {
					if slices.Contains(c.CheckedIn, uuid) {
						continue
					}
					if rond.HasClient(uuid) {
						waiting = true
					} else {
						gone = append(gone, uuid)
					}
				}
				if !waiting && len(gone) > 0 {
					return fmt.Errorf("clients left and did not check in: %v", strings.Join(gone, ", "))
				}
				if !waiting {
					return nil
				}

				time.Sleep(checkpointInterval)
			}
		}),
	},
	{
		HelpShort: "list responses",
		Patterns: []string{
			"responses [id]",
		},
		Call: wrapCLI(func(c *minicli.Command, resp *minicli.Response) error {
			resp.Header = []string{
				"id", "uuid", "name", "response",
			}

			// list of IDs to get responses for. If user specified an ID, we
			// just use that. Otherwise, we use all the command IDs.
			var ids []int

			if c.StringArgs["id"] != "" {
				id, err := strconv.Atoi(c.StringArgs["id"])
				if err != nil {
					return err
				}

				ids = append(ids, id)
			} else {
				ids = slices.Sorted(maps.Keys(rond.GetCommands()))
			}

			// top level directory for responses
			dir := filepath.Join(*f_path, ron.RESPONSE_PATH)

			for _, id := range ids {
				// append command ID for next level of nesting
				dir := filepath.Join(dir, strconv.Itoa(id))

				// should contain directory for each UUID
				uuids, err := ioutil.ReadDir(dir)
				if errors.Is(err, fs.ErrNotExist) && c.StringArgs["id"] == "" {
					// no client has responded to this command
					continue
				} else if err != nil {
					return err
				}

				for _, uuid := range uuids {
					dir := filepath.Join(dir, uuid.Name())

					// read each output file and add a row for it. A file that
					// the client sent can be in a subdirectory.
					err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
						if err != nil || d.IsDir() {
							return err
						}

						name, err := filepath.Rel(dir, path)
						if err != nil {
							return err
						}

						data, err := ioutil.ReadFile(path)
						if err != nil {
							return err
						}

						row := []string{
							strconv.Itoa(id),
							uuid.Name(),
							name,
							string(data),
						}

						resp.Tabular = append(resp.Tabular, row)
						return nil
					})
					if err != nil {
						return err
					}
				}
			}

			return nil
		}),
	},
	{
		HelpShort: "quit",
		Patterns: []string{
			"quit",
		},
		Call: func(_ *minicli.Command, _ chan<- minicli.Responses) {
			os.Exit(0)
		},
	},
}

func parseFilter(s string) (*ron.Filter, error) {
	filter := &ron.Filter{}

	if s == "" {
		return nil, nil
	}

	parts := strings.SplitN(s, "=", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("malformed id=value pair: %v", s)
	}

	switch strings.ToLower(parts[0]) {
	case "uuid":
		filter.UUID = strings.ToLower(parts[1])
	case "hostname":
		filter.Hostname = parts[1]
	case "arch":
		filter.Arch = parts[1]
	case "os":
		filter.OS = parts[1]
	case "ip":
		filter.IP = parts[1]
	case "mac":
		filter.MAC = parts[1]
	default:
		return nil, fmt.Errorf("unknown filter `%v`", parts[0])
	}

	return filter, nil
}
