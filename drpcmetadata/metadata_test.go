// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package drpcmetadata

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeebo/assert"
)

func TestAddGet(t *testing.T) {
	ctx := t.Context()

	{
		metadata, ok := Get(ctx)
		assert.That(t, !ok)
		assert.Nil(t, metadata)
	}

	ctx = Add(ctx, "foo", "bar")

	{
		metadata, ok := Get(ctx)
		assert.That(t, ok)
		assert.Equal(t, metadata, map[string]string{
			"foo": "bar",
		})
	}

	ctx = AddPairs(ctx, map[string]string{
		"ak": "av",
		"bk": "bv",
	})

	{
		metadata, ok := Get(ctx)
		assert.That(t, ok)
		assert.Equal(t, metadata, map[string]string{
			"foo": "bar",
			"ak":  "av",
			"bk":  "bv",
		})
	}
}

func TestEncode(t *testing.T) {
	t.Run("Empty Metadata", func(t *testing.T) {
		var metadata map[string]string
		buf, err := Encode(nil, metadata)
		assert.Nil(t, buf)
		assert.NoError(t, err)
	})

	t.Run("With Metadata", func(t *testing.T) {
		data, err := Encode(nil, map[string]string{
			"test1": "a",
			"test2": "b",
		})
		assert.NoError(t, err)
		assert.That(t, len(data) > 0)
	})
}

func TestDecode(t *testing.T) {
	t.Run("Empty Metadata", func(t *testing.T) {
		metadata, err := Decode(nil)
		assert.NoError(t, err)
		assert.Nil(t, metadata)
	})

	t.Run("With Metadata", func(t *testing.T) {
		data := []byte{0xa, 0x9, 0xa, 0x4, 0x74, 0x65, 0x73, 0x74, 0x12, 0x1, 0x61}
		metadata, err := Decode(data)
		assert.NoError(t, err)
		assert.DeepEqual(t, metadata, map[string]string{"test": "a"})
	})
}

func TestAddLeavesParent(t *testing.T) {
	parent := Add(t.Context(), "parent", "1")

	_ = Add(parent, "child", "2")
	_ = AddPairs(parent, map[string]string{"pair": "3"})

	metadata, _ := Get(parent)
	assert.DeepEqual(t, metadata, map[string]string{"parent": "1"})
}

func TestAddDoesNotRetainPreviousMaps(t *testing.T) {
	base := t.Context()
	ctx := base
	for i := range 100 {
		ctx = Add(ctx, strconv.Itoa(i), "value")
	}
	assert.That(t, ctx.(*metadataContext).Context == base)
	metadata, ok := Get(ctx)
	assert.That(t, ok)
	assert.Equal(t, len(metadata), 100)
}

func TestMetadataSnapshot(t *testing.T) {
	t.Run("edits through Get reach new children", func(t *testing.T) {
		parent := Add(t.Context(), "a", "original")
		metadata, _ := Get(parent)
		metadata["a"] = "edited"
		got, _ := Get(Add(parent, "b", "2"))
		assert.DeepEqual(t, got, map[string]string{"a": "edited", "b": "2"})
		metadata["a"] = "later"
		assert.DeepEqual(t, got, map[string]string{"a": "edited", "b": "2"})
	})

	t.Run("AddPairs with nil returns ctx", func(t *testing.T) {
		ctx := Add(t.Context(), "a", "1")
		assert.That(t, AddPairs(ctx, nil) == ctx)
	})

	t.Run("pairs are copied", func(t *testing.T) {
		pairs := map[string]string{"b": "3"}
		ctx := AddPairs(Add(t.Context(), "a", "1"), pairs)
		pairs["b"] = "later"
		got, _ := Get(ctx)
		assert.DeepEqual(t, got, map[string]string{"a": "1", "b": "3"})
	})

	t.Run("children ignore later edits", func(t *testing.T) {
		child := Add(t.Context(), "a", "1")
		grandchild := Add(child, "b", "2")
		got, _ := Get(child)
		got["a"] = "child"
		got, _ = Get(grandchild)
		assert.DeepEqual(t, got, map[string]string{"a": "1", "b": "2"})
	})

	t.Run("keeps deadline, cancel and values", func(t *testing.T) {
		type key struct{}
		ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), key{}, "value"), time.Hour)
		defer cancel()
		child := AddPairs(Add(ctx, "a", "1"), map[string]string{"b": "2"})
		assert.Equal(t, child.Value(key{}), "value")
		want, _ := ctx.Deadline()
		deadline, ok := child.Deadline()
		assert.That(t, ok && deadline.Equal(want))
		cancel()
		assert.That(t, errors.Is(child.Err(), context.Canceled))
	})
}

func TestMetadataFormatting(t *testing.T) {
	ctx := Add(context.Background(), "trace", "demo-value")
	for _, format := range []string{"%v", "%+v", "%#v"} {
		if got := fmt.Sprintf(format, ctx); strings.Contains(got, "demo-value") {
			t.Errorf("%s exposed metadata: %s", format, got)
		}
	}
}

func TestDecodeDistinctKeys(t *testing.T) {
	md := make(map[string]string)
	for i := range 4096 {
		md[strconv.Itoa(i)] = "value"
	}
	buf, err := Encode(nil, md)
	assert.NoError(t, err)
	got, err := Decode(buf)
	assert.NoError(t, err)
	assert.DeepEqual(t, got, md)
}

func BenchmarkDecodeDistinctKeys(b *testing.B) {
	for _, n := range []int{32, 4096} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			var inputs [128][]byte
			for i := range inputs {
				md := make(map[string]string, n)
				for k := range n {
					md[fmt.Sprintf("key-%d-%d", i, k)] = "value"
				}
				var err error
				inputs[i], err = Encode(nil, md)
				assert.NoError(b, err)
			}
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				_, err := Decode(inputs[i%len(inputs)])
				assert.NoError(b, err)
				i++
			}
		})
	}
}

// String shows the parent chain without the metadata.
func TestContextString(t *testing.T) {
	ctx := Add(context.Background(), "secret", "value")
	assert.Equal(t, fmt.Sprint(ctx), "context.Background.WithMetadata")
	assert.Equal(t, fmt.Sprintf("%#v", ctx), "context.Background.WithMetadata")
}
