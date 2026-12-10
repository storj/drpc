// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcwire

import (
	"testing"

	"github.com/zeebo/assert"
)

func TestAppendParse(t *testing.T) {
	for range 1000 {
		exp := RandFrame()
		rem, got, ok, err := ParseFrame(AppendFrame(nil, exp))
		assert.NoError(t, err)
		assert.That(t, ok)
		assert.Equal(t, len(rem), 0)
		assert.DeepEqual(t, got, exp)
	}
}

func TestKnownPacketKinds(t *testing.T) {
	for _, k := range []Kind{KindInvoke, KindInvokeMetadata, KindMessage, KindError, KindCancel, KindClose, KindCloseSend} {
		assert.True(t, k.Known())
	}
	for _, k := range []Kind{0, 8, 63} {
		assert.False(t, k.Known())
	}
}
