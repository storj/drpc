// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcerr

import (
	"errors"
	"fmt"
	"testing"

	"github.com/zeebo/assert"
)

func TestCode(t *testing.T) {
	// no error should still be nil
	assert.Nil(t, WithCode(nil, 5))

	// no wrapping should be ok
	assert.Equal(t, Code(WithCode(errors.New("test"), 5)), 5)

	// one layer of wrapping that can be unwrapped should be ok
	assert.Equal(t, Code(fmt.Errorf("wrapped: %w", WithCode(errors.New("test"), 5))), 5)

	// the first code among joined errors should be found
	assert.Equal(t, Code(errors.Join(errors.New("a"), WithCode(errors.New("b"), 5), WithCode(errors.New("c"), 6))), 5)
	assert.Equal(t, Code(fmt.Errorf("wrapped: %w", errors.Join(nil, WithCode(errors.New("b"), 5)))), 5)
	assert.Equal(t, Code(errors.Join(errors.New("a"), errors.New("b"))), 0)

	// not implementing any interface should be ok
	assert.Equal(t, Code(errors.New("foo")), 0)

	// cycles should be handled ok
	assert.Equal(t, Code(cycle{}), 0)
	assert.Equal(t, Code(new(joinCycle)), 0)

	// uncomparable should be ok
	assert.Equal(t, Code(uncomparable{}), 0)

	// opaque should remove the code
	assert.Equal(t, Code(opaque{WithCode(errors.New("test"), 5)}), 0)
}

type cycle struct{}

func (s cycle) Error() string { return "cycle" }
func (s cycle) Unwrap() error { return s }

type joinCycle struct{ _ int }

func (s *joinCycle) Error() string   { return "join cycle" }
func (s *joinCycle) Unwrap() []error { return []error{s} }

type uncomparable struct{ _ [0]func() }

func (u uncomparable) Error() string { return "uncomparable" }
func (u uncomparable) Unwrap() error { return u }

type opaque struct{ error }
