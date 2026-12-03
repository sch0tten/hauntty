package daemon

import (
	"log"
	"runtime/debug"
	"sync/atomic"
)

// recoveredPanics counts the panics recoverRequest has caught. The log line
// is what an operator reads; the count is what a test that drives the
// request loop with arbitrary frames checks, since a recovered panic looks
// from the client like a closed connection.
var recoveredPanics atomic.Int64

// recoverRequest is deferred by the goroutine that serves one connection.
// The daemon is the parent of every session's shell on the host, so a panic
// while handling one request must cost that connection, not every session.
// The panic is logged with its stack: it is a bug, and the log is where an
// operator will look for why a request got no answer.
func recoverRequest() {
	if r := recover(); r != nil {
		recoveredPanics.Add(1)
		log.Printf("BUG: panic while serving a request (connection closed, daemon continues): %v\n%s", r, debug.Stack())
	}
}
