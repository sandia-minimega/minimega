// Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package qmp

import (
	"encoding/json"
	"io"
	"testing"
)

func TestQueryMigrateResponseType(t *testing.T) {
	tests := []struct {
		name    string
		reply   map[string]interface{}
		wantErr bool
	}{
		{"object", map[string]interface{}{"return": map[string]interface{}{"status": "setup"}}, false},
		{"empty object", map[string]interface{}{"return": map[string]interface{}{}}, false},
		{"missing", map[string]interface{}{}, true},
		{"null", map[string]interface{}{"return": nil}, true},
		{"string", map[string]interface{}{"return": "active"}, true},
		{"array", map[string]interface{}{"return": []interface{}{}}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &Conn{
				ready:       true,
				enc:         json.NewEncoder(io.Discard),
				messageSync: make(chan map[string]interface{}, 1),
			}
			q.messageSync <- tt.reply

			r, err := q.QueryMigrate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("QueryMigrate() = %v, %v; want error: %v", r, err, tt.wantErr)
			}
		})
	}
}
