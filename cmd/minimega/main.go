// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"runtime/pprof"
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
	f_msaTimeout  = flag.Uint("msa", 10, "meshage MSA timeout")
	f_broadcastIP = flag.String("broadcast", "255.255.255.255", "meshage broadcast address to use")
	f_vlanRange   = flag.String("vlanrange", "101-4096", "default VLAN range for namespaces")
	f_port        = flag.Int("port", 9000, "meshage port to listen on")
	f_force       = flag.Bool("force", false, "force minimega to run even if it appears to already be running")
	f_recover     = flag.Bool("recover", false, "attempt to recover from a previously running instance, with or without -force; like -force, run even if minimega appears to already be running")
	f_nostdin     = flag.Bool("nostdin", false, "disable reading from stdin, useful for putting minimega in the background")
	f_version     = flag.Bool(oneShot("version"), false, "print the version and exit")
	f_context     = flag.String("context", "minimega", "meshage context for discovery")
	f_iomBase     = flag.String("filepath", IOM_PATH, "directory to serve files from")
	f_cli         = flag.Bool(oneShot("cli"), false, "validate and print the minimega cli, in JSON, to stdout and exit")
	f_completion  = flag.String(oneShot("completion"), "", "print a tab-completion script for the given shell (bash, zsh, fish) to stdout and exit")
	f_suggest     = flag.String(oneShot("suggest"), "", "print minicli suggestions for a partial command, one per line, and exit (used by the bash completion script)")
	f_panic       = flag.Bool("panic", false, "panic on SIGINT or SIGTERM, producing stack traces for debugging")
	f_cgroup      = flag.String("cgroup", "/sys/fs/cgroup", "path to cgroup mount for containers and, on cgroup v2, for Firecracker VMs; minimega uses its own cgroup instead when systemd delegates it (Delegate=yes)")
	f_pipe        = flag.String(oneShot("pipe"), "", "read/write to or from a named pipe")
	f_headnode    = flag.String("headnode", "", "mesh node to send all logs to and get all files from")
	f_hashfiles   = flag.Bool("hashfiles", false, "hash files to be served by iomeshage")
	f_absSnapshot = flag.Bool("abssnapshot", false, "use absolute paths to backing images when creating snapshots")

	f_firecrackerDir            = flag.String("firecracker-dir", "/var/lib/minimega/firecracker", "directory for Firecracker jails, instance directories, and the image cache; must be one filesystem")
	f_firecrackerUIDBase        = flag.Uint("firecracker-uid-base", 2000000000, "first uid and gid for jailed Firecracker VMMs; each VM uses the base plus its VM ID, and the restores of one snapshot share a gid below the base")
	f_firecrackerLaunchParallel = flag.Int("firecracker-launch-parallel", 0, "maximum Firecracker VMs that prepare at the same time; 0 means the number of CPUs")
	f_firecrackerStartParallel  = flag.Int("firecracker-start-parallel", 0, "maximum Firecracker VMs that boot at the same time; 0 means the number of CPUs")

	f_e         = flag.Bool(oneShot("e"), false, "execute command on running minimega")
	f_attach    = flag.Bool(oneShot("attach"), false, "attach the minimega command line to a running instance of minimega")
	f_namespace = flag.String("namespace", "", "prepend namespace to all -attach and -e commands")

	hostname string
	reserved = []string{Wildcard}

	attached *miniclient.Conn

	// channel to shutdown minimega
	shutdown   = make(chan os.Signal, 1)
	shutdownMu sync.Mutex

	// teardownSignals catches (and drops) SIGINT/SIGTERM once Shutdown has
	// closed shutdown, so a signal cannot kill minimega mid-teardown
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
	fmt.Println("usage: minimega [option]... [file]...")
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

func localClientRequested(attach, execute bool, pipe string) bool {
	return attach || execute || pipe != ""
}

func main() {
	var err error

	flag.Usage = usage
	flag.Parse()

	// see fcJailerShim()
	if fcJailerShimRequested(flag.Args()) {
		fcJailerShim(flag.Arg(1), flag.Arg(2), flag.Args()[3:])
	}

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

	if *f_absSnapshot {
		backingType = "absolute" // used for command help messages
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
	user, err := user.Current()
	if err != nil {
		log.Fatalln(err)
	}
	if user.Uid != "0" {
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
			parts := []string{}
			if *f_namespace != "" {
				parts = append(parts, "namespace", *f_namespace)
			}

			parts = append(parts, flag.Args()...)

			cmd := quoteJoin(parts, " ")
			if len(parts) == 1 {
				cmd = parts[0]
			}
			log.Info("got command: `%v`", cmd)

			mm.RunAndPrint(cmd, false)
		} else {
			attached = mm
			mm.Attach(*f_namespace)
		}

		return
	}

	fmt.Println(copyright())
	log.Info("%s", versionString())

	firecrackerHostInit()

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

	pid := strconv.Itoa(os.Getpid())
	mustWrite(filepath.Join(*f_base, "minimega.pid"), pid)

	// before the mesh and the command socket accept commands, and before recover
	fcStartupClean()
	if err := skipUsedVMIDs(); err != nil {
		log.Fatal("unable to read base path: %v", err)
	}

	// fan out to the number of cpus on the system if GOMAXPROCS env variable
	// is not set.
	if os.Getenv("GOMAXPROCS") == "" {
		runtime.GOMAXPROCS(runtime.NumCPU())
	}

	// start services
	// NOTE: the plumber needs a reference to the meshage node, and cc
	// needs a reference to the plumber, so the order here counts
	tapReaperStart()

	if err := meshageStart(hostname, *f_context, *f_degree, *f_msaTimeout, *f_broadcastIP, *f_port); err != nil {
		// TODO: we've created the PID file...
		log.Fatal("unable to start meshage: %v", err)
	}

	// wait a bit to let mesh settle
	time.Sleep(500 * time.Millisecond)

	plumberStart(meshageNode)

	if err := setupMeshageLogging(*f_headnode); err != nil {
		log.Fatal("unable to setup mesh logging: %v", err)
	}

	if *f_recover { // has to happen after meshageNode is created
		if err := recover(); err != nil {
			log.Fatal("recovery failed: %v", err)
		}
	}

	// has to happen after meshageNode is created
	GetOrCreateNamespace(DefaultNamespace)
	SetNamespace(DefaultNamespace)

	// set default VLAN range
	vlanRange := strings.Split(*f_vlanRange, "-")
	if len(vlanRange) != 2 {
		log.Fatal("invalid VLAN range provided")
	}

	min, err := strconv.Atoi(vlanRange[0])
	if err != nil {
		log.Fatal("expected integer values for VLAN range")
	}

	max, err := strconv.Atoi(vlanRange[1])
	if err != nil {
		log.Fatal("expected integer values for VLAN range")
	}

	if max <= min {
		log.Fatal("expected min < max for VLAN range")
	}

	if err := vlans.SetRange("", min, max); err != nil {
		log.Fatal("unable to set default VLAN range to %s: %v", *f_vlanRange, err)
	}

	commandSocketStart()

	// set up signal handling
	signal.Notify(shutdown, os.Interrupt, syscall.SIGTERM)

	if !*f_nostdin {
		// start status handler
		go func() {
			status := make(chan string, 16)

			addStatusMessageChannel("localcli", status)

			for {
				select {
				case <-shutdown:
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

	sig := <-shutdown
	if sig != nil {
		log.Warn("caught Ctrl-C, shutting down")

		if *f_panic {
			// panic if we got a signal
			panic("teardown")
		}
	}

	teardown()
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
	signal.Notify(teardownSignals, os.Interrupt, syscall.SIGTERM)
	signal.Stop(shutdown)
	close(shutdown)

	// block forever
	<-make(chan int)
}

func teardown() {
	// destroy all namespaces
	DestroyNamespace(Wildcard)

	// clean-up non-namespace things
	dnsmasqLock.Lock()
	dnsmasqKillAll()
	dnsmasqLock.Unlock()
	ksmDisable()
	containerTeardown()

	if err := bridgesDestroy(); err != nil {
		log.Errorln(err)
	}

	commandSocketRemove()

	if err := os.Remove(filepath.Join(*f_base, "minimega.pid")); err != nil {
		log.Errorln(err)
	}

	if cpuProfileOut != nil {
		pprof.StopCPUProfile()
		cpuProfileOut.Close()
	}
}
