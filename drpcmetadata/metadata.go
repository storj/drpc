// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcmetadata

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/zeebo/errs"
)

// AddPairs returns a context with a copy of ctx's metadata. The supplied
// entries take precedence. Both Add and AddPairs preserve other context
// values, deadlines and cancellation. If metadata is empty, AddPairs returns
// ctx unchanged.
func AddPairs(ctx context.Context, metadata map[string]string) context.Context {
	if len(metadata) == 0 {
		return ctx
	}
	merged := copyMetadata(ctx, len(metadata))
	maps.Copy(merged, metadata)
	return withMetadata(ctx, merged)
}

// Encode generates byte form of the metadata and appends it onto the passed in buffer.
func Encode(buf []byte, metadata map[string]string) ([]byte, error) {
	// Size first so buf grows at most once.
	size := 0
	for key, value := range metadata {
		size += int(entrySize(key, value))
	}
	buf = slices.Grow(buf, size)

	for key, value := range metadata {
		buf = appendEntry(buf, key, value)
	}
	return buf, nil
}

// Decode translate byte form of metadata into key/value metadata.
func Decode(buf []byte) (map[string]string, error) {
	var out map[string]string
	var key, value []byte
	var ok bool
	var err error

	for len(buf) > 0 {
		buf, key, value, ok, err = readEntry(buf)
		if err != nil {
			return nil, err
		} else if !ok {
			return nil, errs.New("invalid data")
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[string(key)] = string(value)
	}

	return out, nil
}

type metadataKey struct{}

type metadataContext struct {
	context.Context
	metadata map[string]string
}

// Keep metadata out of logs, including Go-syntax formatting, but show the
// parent chain as the context package does.
func (ctx *metadataContext) String() string {
	if s, ok := ctx.Context.(fmt.Stringer); ok {
		return s.String() + ".WithMetadata"
	}
	return fmt.Sprintf("%T.WithMetadata", ctx.Context)
}
func (ctx *metadataContext) GoString() string { return ctx.String() }

func (ctx *metadataContext) Value(key any) any {
	if key == (metadataKey{}) {
		return ctx.metadata
	}
	return ctx.Context.Value(key)
}

func withMetadata(ctx context.Context, metadata map[string]string) context.Context {
	// Skip the previous map only when there are no intervening context
	// values, deadlines or cancellation callbacks.
	if parent, ok := ctx.(*metadataContext); ok {
		ctx = parent.Context
	}
	return &metadataContext{Context: ctx, metadata: metadata}
}

func copyMetadata(ctx context.Context, extra int) map[string]string {
	parent, _ := Get(ctx)
	metadata := make(map[string]string, len(parent)+extra)
	maps.Copy(metadata, parent)
	return metadata
}

// Add copies ctx's metadata and sets key to value in the returned context.
// Consecutive calls retain only the latest map. Use AddPairs to set several
// keys with a single copy.
func Add(ctx context.Context, key, value string) context.Context {
	metadata := copyMetadata(ctx, 1)
	metadata[key] = value
	return withMetadata(ctx, metadata)
}

// Get returns the context's metadata map, or nil and false if absent.
// Changes affect subsequent calls to Get, Add and AddPairs on this context.
// Existing copies are independent. Callers must synchronize writes with
// other access to the map.
func Get(ctx context.Context) (map[string]string, bool) {
	metadata, ok := ctx.Value(metadataKey{}).(map[string]string)
	return metadata, ok
}
