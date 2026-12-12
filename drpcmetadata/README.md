# package drpcmetadata

`import "storj.io/drpc/drpcmetadata"`

Package drpcmetadata define the structure of the metadata supported by drpc
library.

## Usage

#### func  Add

```go
func Add(ctx context.Context, key, value string) context.Context
```
Add copies ctx's metadata and sets key to value in the returned context.
Consecutive calls retain only the latest map. Use AddPairs to set several keys
with a single copy.

#### func  AddPairs

```go
func AddPairs(ctx context.Context, metadata map[string]string) context.Context
```
AddPairs returns a context with a copy of ctx's metadata. The supplied entries
take precedence. Both Add and AddPairs preserve other context values, deadlines
and cancellation. If metadata is empty, AddPairs returns ctx unchanged.

#### func  Decode

```go
func Decode(buf []byte) (map[string]string, error)
```
Decode translate byte form of metadata into key/value metadata.

#### func  Encode

```go
func Encode(buf []byte, metadata map[string]string) ([]byte, error)
```
Encode generates byte form of the metadata and appends it onto the passed in
buffer.

#### func  Get

```go
func Get(ctx context.Context) (map[string]string, bool)
```
Get returns the context's metadata map, or nil and false if absent. Changes
affect subsequent calls to Get, Add and AddPairs on this context. Existing
copies are independent. Callers must synchronize writes with other access to the
map.
