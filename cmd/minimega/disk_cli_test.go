// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"reflect"
	"testing"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

func TestSplitImagePartition(t *testing.T) {
	cases := []struct {
		name          string
		in            string
		wantImage     string
		wantPartition string
		wantErr       bool
	}{
		{
			name:      "no partition",
			in:        "/tmp/minimega/files/foo.qcow2",
			wantImage: "/tmp/minimega/files/foo.qcow2",
		},
		{
			name:          "with partition",
			in:            "/tmp/minimega/files/foo.qcow2:2",
			wantImage:     "/tmp/minimega/files/foo.qcow2",
			wantPartition: "2",
		},
		{
			name:          "none partition",
			in:            "/tmp/minimega/files/foo.qcow2:none",
			wantImage:     "/tmp/minimega/files/foo.qcow2",
			wantPartition: "none",
		},
		{
			name:    "too many colons",
			in:      "/tmp/minimega/files/foo.qcow2:2:3",
			wantErr: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			image, partition, err := splitImagePartition(c.in)

			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if image != c.wantImage {
				t.Errorf("image = %q, want %q", image, c.wantImage)
			}
			if partition != c.wantPartition {
				t.Errorf("partition = %q, want %q", partition, c.wantPartition)
			}
		})
	}
}

func TestDiskFileArgs(t *testing.T) {
	cases := []struct {
		cmd         string
		wantOptions []string
		wantFiles   interface{}
	}{
		{
			cmd:       "disk extract foo.qcow2 files a:b c:d",
			wantFiles: []string{"a:b", "c:d"},
		},
		{
			cmd:         `disk extract foo.qcow2 options "-t ext4 -o noload" files a:b`,
			wantOptions: []string{"-t", "ext4", "-o", "noload"},
			wantFiles:   []string{"a:b"},
		},
		{
			cmd:         `disk extract foo.qcow2 options "-t ext4" files a:b c:d`,
			wantOptions: []string{"-t", "ext4"},
			wantFiles:   []string{"a:b", "c:d"},
		},
		{
			cmd:       "disk inject foo.qcow2 files a:b",
			wantFiles: []string{"a:b"},
		},
		{
			cmd:         `disk inject foo.qcow2 options "-o rw" files a:b`,
			wantOptions: []string{"-o", "rw"},
			wantFiles:   "a:b",
		},
	}

	for _, c := range cases {
		t.Run(c.cmd, func(t *testing.T) {
			options, files, err := diskFileArgs(minicli.MustCompile(c.cmd))
			if err != nil {
				t.Fatal(err)
			}

			if !reflect.DeepEqual(options, c.wantOptions) {
				t.Errorf("options = %#v, want %#v", options, c.wantOptions)
			}
			if !reflect.DeepEqual(files, c.wantFiles) {
				t.Errorf("files = %#v, want %#v", files, c.wantFiles)
			}
		})
	}
}
