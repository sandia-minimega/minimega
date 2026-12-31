// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package miniclient

import (
	"encoding/json"
	"net"
	"testing"
)

// FuzzRunStream feeds Run arbitrary reply streams. Error must be nil exactly
// when the stream ends with a final reply: not a status, and no more to come.
func FuzzRunStream(f *testing.F) {
	for _, seed := range []string{
		`{"Rendered":"a"}`,
		`{"More":true}{"Rendered":"b"}`,
		`{"Status":true}`,
		`{"Status":true}{"More":false}`,
		`{"Resp":5}`,
		``,
		`garbage`,
		`{"More":true}`,
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, stream []byte) {
		client, server := net.Pipe()
		done := make(chan struct{})

		go func() {
			defer close(done)
			defer server.Close()

			var req Request
			if json.NewDecoder(server).Decode(&req) != nil {
				return
			}

			_, _ = server.Write(stream)
		}()

		mm := &Conn{url: "fuzz", conn: client, enc: json.NewEncoder(client), dec: json.NewDecoder(client)}

		var (
			last  *Response
			final bool
		)

		for r := range mm.Run("cmd") {
			if final {
				t.Errorf("Run sent %+v after the final reply %+v", *r, *last)
			}

			last = r
			final = !r.Status && !r.More
		}

		client.Close()
		<-done

		if err := mm.Error(); (err == nil) != final {
			t.Errorf("Error() = %v with the last reply %+v; want nil only after a final reply", err, last)
		}
	})
}
