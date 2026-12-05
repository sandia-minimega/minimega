package bridge

import (
	"errors"
	"os"
	"testing"
	"time"
)

// A stat error other than "not exist" must not end tap name allocation.
func TestGenTapNamesSurvivesStatError(t *testing.T) {
	stat := func(p string) (os.FileInfo, error) {
		if p == "/sys/class/net/t0" {
			return nil, errors.New("boom")
		}
		return nil, os.ErrNotExist
	}

	c := make(chan string)
	go genTapNames(c, "t%v", stat, time.Millisecond)

	select {
	case name := <-c:
		if name != "t1" {
			t.Fatalf("got %q, want t1", name)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no tap name produced after stat error")
	}
}
