// Package protocol is the wire contract between a hauntty client and a
// hauntty daemon: the request and response types, the codec that frames
// them, the size limits both sides enforce, and the one way a client may
// reach a daemon's socket.
//
// It also holds the census vocabulary both sides apply to those types: the
// values a census field takes (the tier that censused a guest, the trust
// kind of a guest binary, why a card has no telemetry, the parts a census
// can be narrowed to), the name rules a census request is checked by on
// both sides (CleanUnitNames, CleanPackageNames), and what is derived from
// a census rather than read on a machine (BuildVisibility, UnitCounts,
// MergeFanout). The daemon derives them when it takes a census and the
// client again after it has nested or narrowed one; they are here so that
// package census, which reads censuses, does not link the collectors. The
// numbers behind the health flags are not: they stay beside the code that
// judges by them (package daemon) and travel in every census that carries
// health (HealthThresholds).
//
// ShellQuote is here for the same reason: it is the one rule by which a
// value becomes a word for a POSIX shell, and the client, the daemon and
// package census all quote with it.
//
// A message is one JSON object on one line, over a unix socket that ssh
// forwards. Every operation, every field and the --json schemas are
// described in docs/protocol.md. That document is the contract; the Go
// types here are its implementation and nothing outside this module can
// import them.
//
// Client and daemon are routinely different builds, because a daemon keeps
// executing the code it started with until it is restarted. A field added
// here is therefore optional (omitempty) and a daemon that predates it
// ignores it. A client never relies on a newer field having been honoured:
// it reads the daemon's version or the echo in the answer first.
//
// What this package must never do:
//
//   - import another package of this module. The client, the daemon and the
//     ssh layer all import it, and it is the only thing they share;
//   - open, list or remove anything except the connection it is handed and
//     the socket it is asked to dial;
//   - hold state. SocketDir is the one variable that is ever assigned, and
//     only tests assign it; the other package-level values are read-only
//     tables (CensusAreas) and compiled patterns.
//
// Invariants:
//
//   - A frame is at most MaxFrameBytes, which is larger than the biggest
//     legal message (a MaxTransferBytes body, base64-encoded, inside its
//     envelope). A smaller cap does not fail as a size error: the scanner
//     refuses the line, the connection dies, and the caller sees a broken
//     pipe.
//   - Encoder.Encode writes one whole frame under a mutex, so a command
//     monitor and the request loop can write to the same connection.
//   - A daemon socket is dialed only through DialDaemon. Sockets are
//     reached by name in a directory every local account can write to, and
//     DialDaemon refuses a name, or a target, that the calling user does not
//     own, and after connecting refuses a listener that is not the calling
//     user's own process (the kernel's peer credentials): the first check
//     cannot cover a name created after it.
//   - GuestFileChunk is a safety limit, not a tuning knob: a guest-file-write
//     of 256 KiB leaves qemu-guest-agent unresponsive until it is restarted
//     inside the guest (ADR-0003).
package protocol
