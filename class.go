// Copyright (C) 2026 Storj Labs, Inc.
// See LICENSE for copying information.

package drpc

import (
	"errors"
	"fmt"
)

// Class is a category of errors. An error is in a class if the class created
// or wrapped it anywhere in its chain, which errors.Is(err, class) reports.
// Classes with the same name are the same class.
type Class string

// Error returns the name of the class. It lets a Class be the target of
// errors.Is.
func (c Class) Error() string { return string(c) }

// New returns an error in the class with a message formatted as by
// fmt.Errorf, so a %w verb wraps its operand.
func (c Class) New(format string, args ...any) error {
	return c.Wrap(fmt.Errorf(format, args...))
}

// Wrap returns an error in the class wrapping err, with the class name
// prefixed to its message. It returns nil if err is nil, and err itself if
// it is already the outermost error of the class.
func (c Class) Wrap(err error) error {
	if err == nil {
		return nil
	}
	if cerr, ok := err.(*classError); ok && cerr.class == c { //nolint:errorlint // only the outermost error avoids a repeated prefix
		return err
	}
	return &classError{class: c, err: err}
}

// Has reports whether err is in the class. It is the same as
// errors.Is(err, c).
func (c Class) Has(err error) bool { return errors.Is(err, c) }

// classError is an error in a class.
type classError struct {
	class Class
	err   error
}

// Error returns the message of the wrapped error prefixed by the class name.
func (e *classError) Error() string {
	msg := e.err.Error()
	switch {
	case e.class == "":
		return msg
	case msg == "":
		return string(e.class)
	default:
		return string(e.class) + ": " + msg
	}
}

// Unwrap returns the wrapped error.
func (e *classError) Unwrap() error { return e.err }

// Is reports whether target is the class of the error.
func (e *classError) Is(target error) bool {
	c, ok := target.(Class)
	return ok && c == e.class
}
