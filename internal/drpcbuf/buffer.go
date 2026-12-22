// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

// Package drpcbuf decides whether marshal results can be reused as scratch.
package drpcbuf

import (
	"reflect"
	"unsafe"

	"storj.io/drpc"
)

// bytes recognizes byte slices, including named types.
func bytes(msg drpc.Message) ([]byte, bool) {
	if b, ok := msg.([]byte); ok {
		return b, true
	}
	v := reflect.ValueOf(msg)
	if v.Kind() == reflect.Slice && v.Type().Elem().Kind() == reflect.Uint8 {
		return v.Bytes(), true
	}
	return nil, false
}

// Reusable reports whether data, an encoder's result for msg, can be reused
// as scratch for the next marshal call. It is false for empty data, for
// data with a capacity over limit, unless limit is 0, and for data sharing
// storage with a byte slice msg, as a zero-copy encoding can return. Other
// message types can't be checked: the encoder's result may still be
// borrowed from them.
func Reusable(msg drpc.Message, data []byte, limit int) bool {
	if len(data) == 0 || (limit > 0 && cap(data) > limit) {
		return false
	}
	if b, ok := bytes(msg); ok {
		// Check the offset without scanning the message or reading its bytes.
		offset := uintptr(unsafe.Pointer(unsafe.SliceData(data))) - uintptr(unsafe.Pointer(unsafe.SliceData(b)))
		return offset >= uintptr(cap(b))
	}
	return true
}
