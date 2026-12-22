# package drpcbuf

`import "storj.io/drpc/internal/drpcbuf"`

Package drpcbuf decides whether marshal results can be reused as scratch.

## Usage

#### func  Reusable

```go
func Reusable(msg drpc.Message, data []byte, limit int) bool
```
Reusable reports whether data, an encoder's result for msg, can be reused as
scratch for the next marshal call. It is false for empty data, for data with a
capacity over limit, unless limit is 0, and for data sharing storage with a byte
slice msg, as a zero-copy encoding can return. Other message types can't be
checked: the encoder's result may still be borrowed from them.
