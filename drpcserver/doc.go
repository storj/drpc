// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

// Package drpcserver allows one to execute registered rpcs.
//
// A connection carries one rpc at a time, and the connection's reader hands
// each message to the handler before it reads anything after it. A handler
// that stops receiving while the client is still sending therefore keeps the
// connection from reading further, so it also does not see the client close
// or cancel the stream until the client gives up and closes the connection.
// A handler that stops receiving early should return instead of waiting on
// the stream context.
package drpcserver
