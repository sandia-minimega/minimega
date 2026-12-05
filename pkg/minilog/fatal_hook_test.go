package minilog

// fatalNoExit runs f with the process exit replaced by a no-op.
func fatalNoExit(f func()) {
	old := exit
	exit = func(int) {}
	defer func() { exit = old }()
	f()
}
