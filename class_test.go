// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package drpc

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/zeebo/assert"
)

func TestClass(t *testing.T) {
	t.Run("Nil", func(t *testing.T) {
		assert.Nil(t, ClosedError.Wrap(nil))
		assert.False(t, ClosedError.Has(nil))
	})

	t.Run("Message", func(t *testing.T) {
		assert.Equal(t, ClosedError.New("conn %d", 1).Error(), "closed: conn 1")
		assert.Equal(t, ClosedError.Wrap(errors.New("")).Error(), "closed")
		assert.Equal(t, Class("").Wrap(io.EOF).Error(), "EOF")
	})

	t.Run("Membership", func(t *testing.T) {
		err := ProtocolError.Wrap(io.EOF)
		assert.That(t, errors.Is(err, ProtocolError))
		assert.That(t, ProtocolError.Has(err))
		assert.That(t, errors.Is(err, io.EOF))
		assert.False(t, errors.Is(err, ClosedError))
		assert.False(t, errors.Is(errors.New("protocol error"), ProtocolError))
	})

	t.Run("Nested", func(t *testing.T) {
		err := fmt.Errorf("context: %w", Class("outer").Wrap(ClosedError.Wrap(io.EOF)))
		assert.Equal(t, err.Error(), "context: outer: closed: EOF")
		assert.That(t, errors.Is(err, Class("outer")))
		assert.That(t, errors.Is(err, ClosedError))
		assert.That(t, errors.Is(err, io.EOF))
	})

	t.Run("Joined", func(t *testing.T) {
		err := errors.Join(io.EOF, InternalError.New("bad"))
		assert.That(t, errors.Is(err, InternalError))
		assert.That(t, errors.Is(err, io.EOF))
	})

	t.Run("FormatWraps", func(t *testing.T) {
		err := InternalError.New("read: %w", io.ErrUnexpectedEOF)
		assert.Equal(t, err.Error(), "internal error: read: unexpected EOF")
		assert.That(t, errors.Is(err, io.ErrUnexpectedEOF))
	})

	t.Run("NoRepeatedPrefix", func(t *testing.T) {
		err := ClosedError.New("gone")
		assert.Equal(t, ClosedError.Wrap(err), err)
		assert.Equal(t, ClosedError.Wrap(Error.Wrap(err)).Error(), "closed: drpc: closed: gone")
	})
}
