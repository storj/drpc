// Copyright (C) 2021 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcenc

import "storj.io/drpc"

// MarshalAppend appends the encoded message to buf. It uses
// enc.MarshalAppend when available and falls back to enc.Marshal. Some
// encodings return storage owned by msg when buf is empty. Only reuse buf.
func MarshalAppend(msg drpc.Message, enc drpc.Encoding, buf []byte) (data []byte, err error) {
	if ma, ok := enc.(interface {
		MarshalAppend(buf []byte, msg drpc.Message) ([]byte, error)
	}); ok {
		return ma.MarshalAppend(buf, msg)
	}
	data, err = enc.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return append(buf, data...), nil
}
