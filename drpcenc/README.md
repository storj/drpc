# package drpcenc

`import "storj.io/drpc/drpcenc"`

Package drpcenc holds some helper functions for encoding messages.

## Usage

#### func  MarshalAppend

```go
func MarshalAppend(msg drpc.Message, enc drpc.Encoding, buf []byte) (data []byte, err error)
```
MarshalAppend appends the encoded message to buf. It uses enc.MarshalAppend when
available and falls back to enc.Marshal. Some encodings return storage owned by
msg when buf is empty. Only reuse buf.
