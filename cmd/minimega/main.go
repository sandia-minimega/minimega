// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sandia-minimega/minimega/v2/internal/bridge"
	"github.com/sandia-minimega/minimega/v2/internal/version"
	"github.com/sandia-minimega/minimega/v2/internal/vlans"
	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
	"github.com/sandia-minimega/minimega/v2/pkg/minipager"

	"github.com/peterh/liner"
)

const (
	BASE_PATH = "/tmp/minimega"
	IOM_PATH  = "/tmp/minimega/files"
	Wildcard  = "all"
	Localhost = "localhost"
)

// oneShotFlags holds the flags that make minimega print and exit, or act as
// a client. deploy does not copy them to the remote minimega.
var oneShotFlags = map[string]bool{}

// oneShot marks the flag name as one-shot and returns it.
func oneShot(name string) string {
	oneShotFlags[name] = true
	return name
}

var (
	f_base        = flag.String("base", BASE_PATH, "base path for minimega data")
	f_degree      = flag.Uint("degree", 0, "meshage starting degree")
	f_msaTimeout  = flag.Uint("msa", 10, "meshage MSA timeout in seconds (at least 1)")
	f_broadcastIP = flag.String("broadcast", "255.255.255.255", "meshage broadcast address to use")
	f_vlanRange   = flag.String("vlanrange", "101-4096", "default VLAN range for namespaces")
	f_port        = flag.Int("port", 9000, "meshage port to listen on")
	f_force       = flag.Bool("force", false, "force minimega to run even if it appears to already be running")
	f_recover     = flag.Bool("recover", false, "attempt to recover from a previously running instance, with or without -force; like -force, run even if minimega appears to already be running")
	f_nostdin     = flag.Bool("nostdin", false, "disable reading from stdin, useful for putting minimega in the background")
	f_version     = flag.Bool(oneShot("version"), false, "print the version and exit")
	f_context     = flag.String("context", "minimega", "meshage context for discovery")
	f_iomBase     = flag.String("filepath", IOM_PATH, "directory to serve files from (if -base is not the default, "+IOM_PATH+" means <base>/files)")
	f_cli         = flag.Bool(oneShot("cli"), false, "validate and print the minimega cli, in JSON, to stdout and exit")
	f_completion  = flag.String(oneShot("completion"), "", "print a tab-completion script for the given shell (bash, zsh, fish) to stdout and exit")
	f_suggest     = flag.String(oneShot("suggest"), "", "print minicli suggestions for a partial command, one per line, and exit (used by the bash completion script)")
	f_panic       = flag.Bool("panic", false, "panic on SIGINT, SIGTERM, or SIGHUP, producing stack traces for debugging")
	f_cgroup      = flag.String("cgroup", "/sys/fs/cgroup", "path to cgroup mount")
	f_pipe        = flag.String(oneShot("pipe"), "", "read/write to or from a named pipe")
	f_headnode    = flag.String("headnode", "", "mesh node to send all logs to and get all files from")
	f_hashfiles   = flag.Bool("hashfiles", false, "hash files to be served by iomeshage")
	f_absSnapshot = flag.Bool("abssnapshot", false, "use absolute paths to backing images when creating snapshots")

	f_e         = flag.Bool(oneShot("e"), false, "execute command on running minimega")
	f_attach    = flag.Bool(oneShot("attach"), false, "attach the minimega command line to a running instance of minimega")
	f_namespace = flag.String("namespace", "", "prepend namespace to all -attach and -e commands")

	hostname string
	reserved = []string{Wildcard}

	attached *miniclient.Conn

	// channel to shutdown minimega
	shutdown   = make(chan os.Signal, 1)
	shutdownMu sync.Mutex

	// teardownSignals catches (and drops) the signals of shutdownSignals once
	// Shutdown has closed shutdown, so a signal cannot kill minimega mid-teardown
	teardownSignals = make(chan os.Signal, 1)
)

const poeticDeath = `Willst du immer weiterschweifen?
Sieh, das Gute liegt so nah.
Lerne nur das Glück ergreifen,
denn das Glück ist immer da.`

func versionString() string {
	return fmt.Sprintf("minimega %s %s %s", version.Version, version.Revision, version.Date)
}

// copyright returns the minimega copyright banner with the current year.
func copyright() string {
	return fmt.Sprintf(`minimega, Copyright %d National Technology & Engineering Solutions of Sandia, LLC (NTESS).
Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
rights in this software.`, time.Now().Year())
}

func usage() {
	fmt.Println("usage: minimega [option]...")
	flag.PrintDefaults()
}

// suggestSet reports whether the -suggest flag was explicitly provided on
// the command line, as opposed to left at its zero value default. This
// distinguishes `-suggest ""` (asking for top-level command suggestions)
// from not passing -suggest at all.
func suggestSet() bool {
	var set bool
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "suggest" {
			set = true
		}
	})
	return set
}

func containerShimRequested() bool {
	return flag.NArg() > 1 && flag.Arg(0) == CONTAINER_MAGIC
}

// endsMinimega returns true if line is a command that ends the local minimega,
// which closes the client's connection.
func endsMinimega(line string) bool {
	cmd, err := minicli.Compile(line)

	return err == nil && cmd != nil && !hasCommand(cmd, "mesh send") &&
		(hasCommand(cmd, "quit") || hasCommand(cmd, "nuke"))
}

func localClientRequested(attach, execute bool, pipe string) bool {
	return attach || execute || pipe != ""
}

func main() {
	var err error

	flag.Usage = usage
	flag.Parse()

	// generates a tab-completion script from the flags registered above,
	// so this needs to happen after flag.Parse() but doesn't depend on
	// anything else minimega sets up
	if *f_completion != "" {
		script, err := shellCompletion(*f_completion)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Print(script)
		os.Exit(0)
	}

	if suggestSet() {
		cliSetup()
		fmt.Println(strings.Join(minicli.Suggest(*f_suggest), "\n"))
		os.Exit(0)
	}

	// Apply environment-backed defaults unless this is an internal container shim.
	if !containerShimRequested() {
		if err := applyEnvironmentFlagDefaults(localClientRequested(*f_attach, *f_e, *f_pipe)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}

	log.Init()
	logLevel = log.LevelFlag

	// see containerShim()
	if containerShimRequested() {
		containerShim()
	}

	cliSetup()

	if *f_cli {
		if err := minicli.Validate(); err != nil {
			log.Fatalln(err)
		}

		doc, err := minicli.Doc()
		if err != nil {
			log.Fatal("failed to generate docs: %v", err)
		}
		fmt.Println(doc)
		os.Exit(0)
	}

	if *f_version {
		fmt.Println(versionString())
		os.Exit(0)
	}

	// see pipeMMHandler in plumber.go
	if *f_pipe != "" {
		pipeMMHandler()
		return
	}

	// warn if we're not root
	if os.Getuid() != 0 {
		log.Warnln("not running as root")
	}

	// set global for hostname
	hostname, err = os.Hostname()
	if err != nil {
		log.Fatalln(err)
	}

	if isReserved(hostname) {
		log.Warn("hostname `%s` is a reserved word -- abandon all hope, ye who enter here", hostname)
	}

	// Don't allow a minimega instance to point to itself as the headnode, which
	// would break mesh logging and iomeshage.
	if *f_headnode == hostname {
		headnode := ""
		f_headnode = &headnode
	}

	// special case, catch -e and execute a command on an already running
	// minimega instance
	if *f_e || *f_attach {
		// try to connect to the local minimega
		mm, err := miniclient.Dial(*f_base)
		if err != nil {
			log.Fatalln(err)
		}
		mm.Pager = minipager.DefaultPager
		mm.TTY = minipager.IsTerminal()

		if *f_e {
			// one argument is a whole command
			cmd := flag.Arg(0)
			if flag.NArg() > 1 {
				cmd = quoteJoin(flag.Args())
			}
			// a blank line or a comment after "namespace x" would select x for all clients
			text := strings.TrimSpace(cmd)
			bare := text == "" && flag.NArg() > 0 || strings.HasPrefix(text, minicli.CommentLeader)
			if *f_namespace != "" && !bare {
				cmd = "namespace " + quoteArg(*f_namespace) + " " + cmd
			}
			log.Info("got command: `%v`", cmd)

			mm.RunAndPrint(cmd, false)

			if err := mm.Error(); err != nil && !endsMinimega(cmd) {
				log.Fatalln(err)
			}
		} else {
			attached = mm
			mm.Attach(*f_namespace)
		}

		return
	}

	fmt.Println(copyright())
	log.Info("%s", versionString())

	// set up signal handling before startup changes the host
	notifyShutdown()
	unwatch := watchStart()

	// check all the external dependencies
	if err := checkExternal(); err != nil {
		log.Warnln(err.Error())
	} else if err := bridge.CleanStaleMirrors(cleanKeep(*f_recover)...); err != nil {
		log.Warn("unable to remove stale capture mirrors: %v", err)
	}

	// rebase f_iomBase if f_base changed but iomBase did not
	if *f_base != BASE_PATH && *f_iomBase == IOM_PATH {
		*f_iomBase = filepath.Join(*f_base, "files")
	}

	// check for a running instance of minimega
	if _, err := os.Stat(filepath.Join(*f_base, "minimega")); err == nil {
		if *f_force {
			log.Warn("minimega may already be running, proceed with caution")

			if err := os.Remove(filepath.Join(*f_base, "minimega")); err != nil {
				log.Fatalln(err)
			}
		} else if *f_recover {
			if err := os.Remove(filepath.Join(*f_base, "minimega")); err != nil {
				log.Fatalln(err)
			}

			// an attempt to recover will happen later after the mesh is initialized
		} else {
			log.Fatalln("minimega appears to already be running, override with -force")
		}
	}

	// attempt to set up the base path
	if err := os.MkdirAll(*f_base, os.FileMode(0o770)); err != nil {
		log.Fatal("mkdir base path: %v", err)
	}

	// recovery still reads the container directories
	clean := func() {}
	if *f_force && !*f_recover {
		clean = containerCleanDead
	}
	if err := lockBase(clean); err != nil {
		log.Warn("unable to lock the base directory %v: %v", *f_base, err)
	}

	pidFile := filepath.Join(*f_base, "minimega.pid")
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0664); err != nil {
		log.Fatal("write %v failed: %v", pidFile, err)
	}

	// fan out to the number of cpus on the system if GOMAXPROCS env variable
	// is not set.
	if os.Getenv("GOMAXPROCS") == "" {
		runtime.GOMAXPROCS(runtime.NumCPU())
	}

	// start services
	// NOTE: cc needs a reference to the plumber, which meshageStart makes, so
	// the order here counts
	tapReaperStart()

	if err := meshageStart(hostname, *f_context, *f_degree, *f_msaTimeout, *f_broadcastIP, *f_port); err != nil {
		// TODO: we've created the PID file...
		log.Fatal("unable to start meshage: %v", err)
	}

	// wait a bit to let mesh settle
	time.Sleep(500 * time.Millisecond)

	if err := startMeshageLogging(*f_headnode); err != nil {
		log.Fatal("unable to setup mesh logging: %v", err)
	}

	if *f_recover { // has to happen after meshageNode is created
		if err := recoverState(); err != nil {
			log.Fatal("recovery failed: %v", err)
		}
	}

	// has to happen after meshageNode is created
	GetOrCreateNamespace(DefaultNamespace)
	SetNamespace(DefaultNamespace)

	// set default VLAN range
	if err := setStartVLANs(*f_vlanRange); err != nil {
		log.Fatalln(err)
	}

	unwatch()

	commandSocketStart()

	done := make(chan struct{})

	if !*f_nostdin {
		// start status handler
		go func() {
			status := make(chan string, 16)

			addStatusMessageChannel("localcli", status)

			for {
				select {
				case <-done:
					delStatusMessageChannel("localcli")
					return
				case s := <-status:
					minipager.DefaultPager.Page(s)
				}
			}
		}()

		// start CLI
		input := liner.NewLiner()
		defer input.Close()

		go func() {
			cliLocal(input)
			Shutdown("quitting")
		}()
	}

	// only main receives from shutdown, because a signal is sent only once
	sig := <-shutdown
	close(done)
	if sig != nil {
		log.Warn("caught Ctrl-C, shutting down")

		if *f_panic {
			// panic if we got a signal
			panic("teardown")
		}
	}

	teardown()
}

// setStartVLANs sets the default VLAN range from the value of -vlanrange.
func setStartVLANs(value string) error {
	vlanRange := strings.Split(value, "-")
	if len(vlanRange) != 2 {
		return errors.New("invalid VLAN range provided")
	}

	min, err := strconv.Atoi(vlanRange[0])
	if err != nil {
		return errors.New("expected integer values for VLAN range")
	}

	max, err := strconv.Atoi(vlanRange[1])
	if err != nil {
		return errors.New("expected integer values for VLAN range")
	}

	if max <= min {
		return errors.New("expected min < max for VLAN range")
	}

	if err := vlans.SetStartRange(min, max); err != nil {
		return fmt.Errorf("unable to set default VLAN range to %s: %w", value, err)
	}

	return nil
}

// shutdownSignals returns the signals that shut minimega down. It leaves out
// SIGHUP when it is ignored, as under nohup.
func shutdownSignals() []os.Signal {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}

	return signals
}

// notifyShutdown sends the signals of shutdownSignals to shutdown. After Shutdown,
// shutdown is closed, and a signal would panic.
func notifyShutdown() {
	// Shutdown never unlocks shutdownMu
	if shutdownMu.TryLock() {
		defer shutdownMu.Unlock()

		signal.Notify(shutdown, shutdownSignals()...)
	}
}

// watchStart ends minimega on the second signal, until the caller calls the
// returned function. The first signal waits in shutdown until startup is done.
func watchStart() func() {
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, shutdownSignals()...)

	done := make(chan struct{})
	go func() {
		defer close(done)

		first := true
		for sig := range signals {
			if first {
				first = false
				log.Warn("caught %v during startup, shutting down once it completes (another SIGINT or SIGTERM exits immediately, without teardown)", sig)
			} else if sig != syscall.SIGHUP { // a closing terminal can send it twice
				log.Fatal("caught %v during startup, exiting without teardown", sig)
			}
		}
	}()

	return func() {
		signal.Stop(signals)
		close(signals)
		<-done
	}
}

func Shutdown(format string, args ...interface{}) {
	// make sure we only close the shutdown channel once. There's no reason to
	// unlock since we can only shutdown once.
	shutdownMu.Lock()

	msg := fmt.Sprintf(format, args...)

	// Some callstack voodoo magic
	if pc, _, _, ok := runtime.Caller(1); ok {
		if fn := runtime.FuncForPC(pc); fn != nil {
			file, line := fn.FileLine(pc)
			file = filepath.Base(file)

			log.Warn("shutdown initiated by %v:%v: %v", file, line, msg)
		}
	}

	// stop signal delivery first: sending on a closed channel panics, even
	// from os/signal's non-blocking send. Register teardownSignals before
	// that: signal.Stop on the last subscriber restores the default action,
	// which would kill minimega mid-teardown.
	signal.Notify(teardownSignals, shutdownSignals()...)
	signal.Stop(shutdown)
	close(shutdown)

	// block forever
	<-make(chan int)
}

func teardown() {
	// a command that launches a VM after this point would leave it behind
	commandSocketClose()

	endAllRemoteCCMounts()

	// destroy all namespaces
	if err := DestroyNamespace(Wildcard); err != nil {
		log.Error("unable to destroy all namespaces: %v", err)
	}

	// clean-up non-namespace things
	dnsmasqLock.Lock()
	if err := dnsmasqKillAll(); err != nil {
		log.Error("unable to kill all dnsmasq servers: %v", err)
	}
	dnsmasqLock.Unlock()
	if ksmEnabled {
		if err := ksmDisable(); err != nil {
			log.Error("unable to restore the ksm values: %v", err)
		}
	}
	containerTeardown()

	if err := bridgesDestroy(); err != nil {
		log.Errorln(err)
	}

	commandSocketRemove()

	if err := os.Remove(filepath.Join(*f_base, "minimega.pid")); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Errorln(err)
	}

	stopCPUProfileAtExit()
}
