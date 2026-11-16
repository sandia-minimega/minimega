// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package iomeshage

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sandia-minimega/minimega/v2/internal/meshage"
)

// TestNotFoundWrapsErrNotFound checks that callers can match a file no node
// has with errors.Is, whatever the error text says.
func TestNotFoundWrapsErrNotFound(t *testing.T) {
	iom, err := New(t.TempDir(), &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := iom.Stream("missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Stream: got %v, want ErrNotFound", err)
	}
	if _, err := iom.whoHas("missing", 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("whoHas: got %v, want ErrNotFound", err)
	}
}

func TestInfoReturnsLocalListError(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "one.txt"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(base, "two.txt")); err != nil {
		t.Fatal(err)
	}

	iom, err := New(base, &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	if files, err := iom.Info("*.txt"); err == nil {
		t.Fatalf("Info(*.txt) = %v, nil; want the error for the dangling symlink", files)
	}
}

// TestInfoKeepsMeshMatchesOnLocalError checks that a failed local listing
// does not drop the matches that a peer on the mesh returns.
func TestInfoKeepsMeshMatchesOnLocalError(t *testing.T) {
	base := t.TempDir()
	if err := os.Symlink("missing", filepath.Join(base, "two.txt")); err != nil {
		t.Fatal(err)
	}

	iom, err := New(base, &meshage.Node{}, "", false)
	if err != nil {
		t.Fatal(err)
	}

	iom.broadcast = func(body interface{}) ([]string, error) {
		m := body.(*Message)
		iom.Messages <- &meshage.Message{Body: Message{
			Type:     TYPE_RESPONSE,
			From:     "peer",
			Filename: m.Filename,
			TID:      m.TID,
			ACK:      true,
			Glob:     []string{"peer.txt"},
		}}

		return []string{"peer"}, nil
	}

	files, err := iom.Info("*.txt")
	if err == nil {
		t.Error("Info(*.txt) error = nil, want the error for the dangling symlink")
	}
	if len(files) != 1 || files[0] != "peer.txt" {
		t.Errorf("Info(*.txt) files = %v, want [peer.txt]", files)
	}
}
