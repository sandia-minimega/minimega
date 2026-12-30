package main

import (
	"errors"
	"os"
	"testing"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
)

// A remote that cannot run a command must still answer, otherwise the sender
// waits forever (default mesh timeout) holding meshageCommandLock.
func TestMeshageExecRepliesOnInvalid(t *testing.T) {
	cases := map[string]minicli.Command{
		"uncompilable":  {Original: "this is not a command"},
		"bad namespace": {Original: "version", Namespace: "bad name!"},
	}

	for name, c := range cases {
		resp := meshageExec(meshageCommand{Command: c, TID: 42})
		if resp.TID != 42 || resp.Error == "" {
			t.Errorf("%s: want error response for TID 42, got %#v", name, resp)
		}
	}
}

// A command with no response, and an empty command line, ended the remote with a panic.
func TestMeshageExecNoResponse(t *testing.T) {
	setTestHostname()

	for _, tc := range []struct {
		name string
		line string
		want string
	}{
		{"empty batch", ".filter host=nomatch echo x", "no response to command from mesh: `.filter host=nomatch echo x`"},
		{"no batch", ".csv true .filter host=nomatch echo x", "no response to command from mesh: `.csv true .filter host=nomatch echo x`"},
		{"comment", "# x", "no response to command from mesh: `# x`"},
		{"empty line", "", "invalid command from mesh: ``"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := meshageExec(meshageCommand{Command: minicli.Command{Original: tc.line}, TID: 42})
			if resp.TID != 42 || resp.Host != hostname || resp.Error != tc.want {
				t.Errorf("got TID %d, host %q, and error %q, want 42, %q, and %q", resp.TID, resp.Host, resp.Error, hostname, tc.want)
			}
		})
	}
}

// The response of a failed preprocessor had no host, so the source of the command did not find it.
func TestMeshageExecPreprocessError(t *testing.T) {
	setTestHostname()

	orig := minicli.Preprocessor
	t.Cleanup(func() { minicli.Preprocessor = orig })

	minicli.Preprocessor = func(*minicli.Command) error { return errors.New("no such file") }

	resp := meshageExec(meshageCommand{Command: minicli.Command{Original: "echo x", Preprocess: true}, TID: 42})
	if resp.TID != 42 || resp.Host != hostname || resp.Error != "no such file" {
		t.Errorf("got TID %d, host %q, and error %q, want 42, %q, and %q", resp.TID, resp.Host, resp.Error, hostname, "no such file")
	}
}

// A response that names its host keeps it. The builtins of minicli use the name of the machine.
func TestMeshageExecKeepsHost(t *testing.T) {
	want, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}

	orig := hostname
	t.Cleanup(func() { hostname = orig })

	hostname = "not-" + want

	resp := meshageExec(meshageCommand{Command: minicli.Command{Original: ".env HOME"}, TID: 42})
	if resp.TID != 42 || resp.Host != want || resp.Error != "" {
		t.Errorf("got TID %d, host %q, and error %q, want 42, %q, and no error", resp.TID, resp.Host, resp.Error, want)
	}
}
