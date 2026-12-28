module github.com/sandia-minimega/minimega/v2

go 1.24.0

require (
	github.com/Harvey-OS/ninep v0.0.0-20200724082702-d30a6d4f9789
	github.com/anthonynsimon/bild v0.14.0
	github.com/c9s/goprocinfo v0.0.0-20210130143923-c95fcf8c64a8
	github.com/charmbracelet/bubbletea v1.3.10
	github.com/dutchcoders/goftp v0.0.0-20170301105846-ed59a591ce14
	github.com/fsnotify/fsnotify v1.10.1
	github.com/goftp/server v0.0.0-20200708154336-f64f7c2d8a42
	github.com/gopacket/gopacket v1.6.1
	github.com/jbuchbinder/gopnm v0.0.0-20251119211316-bb594e0d2e34
	github.com/kr/pty v1.1.8
	github.com/miekg/dns v1.1.72
	github.com/nfnt/resize v0.0.0-20180221191011-83c6a9932646
	github.com/peterh/liner v1.2.2
	github.com/stargrave/goircd v0.0.0-00010101000000-000000000000
	github.com/thoj/go-ircevent v0.0.0-20210723090443-73e444401d64
	github.com/twmb/murmur3 v1.1.8
	github.com/vishvananda/netlink v1.3.1
	github.com/ziutek/telnet v0.1.0
	go.uber.org/goleak v1.3.0
	golang.org/x/crypto v0.48.0
	golang.org/x/net v0.50.0
	golang.org/x/sys v0.41.0
	golang.org/x/term v0.40.0
	golang.org/x/tools v0.42.0
	google.golang.org/grpc v1.80.0
	google.golang.org/protobuf v1.36.12
)

require (
	github.com/aymanbagabas/go-osc52/v2 v2.0.1 // indirect
	github.com/charmbracelet/colorprofile v0.2.3-0.20250311203215-f60798e515dc // indirect
	github.com/charmbracelet/lipgloss v1.1.0 // indirect
	github.com/charmbracelet/x/ansi v0.10.1 // indirect
	github.com/charmbracelet/x/cellbuf v0.0.13-0.20250311204145-2c3ea96c31dd // indirect
	github.com/charmbracelet/x/term v0.2.1 // indirect
	github.com/clipperhouse/uax29/v2 v2.7.0 // indirect
	github.com/creack/pty v1.1.24 // indirect
	github.com/erikgeiser/coninput v0.0.0-20211004153227-1c3628e74d0f // indirect
	github.com/lucasb-eyer/go-colorful v1.2.0 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/mattn/go-localereader v0.0.1 // indirect
	github.com/mattn/go-runewidth v0.0.20 // indirect
	github.com/muesli/ansi v0.0.0-20230316100256-276c6243b2f6 // indirect
	github.com/muesli/cancelreader v0.2.2 // indirect
	github.com/muesli/termenv v0.16.0 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	github.com/vishvananda/netns v0.0.5 // indirect
	github.com/xo/terminfo v0.0.0-20220910002029-abceb7e1c41e // indirect
	golang.org/x/mod v0.33.0 // indirect
	golang.org/x/sync v0.19.0 // indirect
	golang.org/x/text v0.34.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260120221211-b8f7ae30c516 // indirect
)

replace github.com/Harvey-OS/ninep => github.com/jcrussell/ninep v0.0.0-20180619175724-35ad2879c0a3

replace github.com/dutchcoders/goftp => ./packages/github.com/dutchcoders/goftp

replace github.com/goftp/server => ./packages/github.com/goftp/server

replace github.com/stargrave/goircd => ./packages/github.com/stargrave/goircd

replace github.com/thoj/go-ircevent => ./packages/github.com/thoj/go-ircevent
