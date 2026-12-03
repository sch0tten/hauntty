package cli

import (
	"fmt"

	"github.com/sch0tten/hauntty/internal/protocol"
)

// readFollowing sends one read request on an open connection and hands the
// lines of each response to emit, until the daemon has answered the whole
// range that was asked for. A daemon caps what one response carries
// (protocol.MaxReadBytes) and says in next_offset where the rest starts; a
// daemon older than the cap never sets it and is read in one response, as
// before.
//
// The continuation offset is the daemon's word, so it is followed only when
// it is the line after the ones just received. Anything else (backwards, a
// gap, no lines at all) would repeat or skip output, or never end.
func readFollowing(enc *protocol.Encoder, dec *protocol.Decoder, req protocol.Request, emit func([]string)) error {
	for {
		if err := enc.Encode(&req); err != nil {
			return err
		}
		var r protocol.Response
		if err := dec.Decode(&r); err != nil {
			return err
		}
		if r.Op == protocol.OpError {
			return fmt.Errorf("%s", r.Error)
		}
		emit(r.DataLines)
		if r.NextOffset == 0 {
			return nil
		}
		if len(r.DataLines) == 0 || r.NextOffset != req.Offset+len(r.DataLines) {
			return fmt.Errorf("read: the daemon's continuation offset %d does not follow the %d line(s) it sent from offset %d",
				r.NextOffset, len(r.DataLines), req.Offset)
		}
		req.Offset = r.NextOffset
		if req.Limit > 0 {
			if req.Limit -= len(r.DataLines); req.Limit <= 0 {
				return nil
			}
		}
	}
}
