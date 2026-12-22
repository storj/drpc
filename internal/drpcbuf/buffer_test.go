// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcbuf

import "testing"

func TestReusable(t *testing.T) {
	type payload []byte
	b := []byte("header-body-trailer")
	body := b[7:11:11]
	for _, tt := range []struct {
		msg   any
		data  []byte
		limit int
		want  bool
	}{
		{b, b, 0, false},
		{b, body, 0, false},
		{payload(b), b, 0, false},
		{payload(b), body, 0, false},
		{b, []byte("body"), 0, true},
		{b[:7:7], body, 0, true},
		{[]uint16{1}, body, 0, true},
		{nil, body, 0, true},
		{[]byte(nil), nil, 0, false},
		{b[:7:7], body, 4, true},
		{b[:7:7], body, 3, false},
	} {
		if got := Reusable(tt.msg, tt.data, tt.limit); got != tt.want {
			t.Errorf("Reusable(%T, %q, %d) = %v, want %v", tt.msg, tt.data, tt.limit, got, tt.want)
		}
	}
}
