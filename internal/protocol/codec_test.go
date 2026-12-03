package protocol

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
)

// A frame carrying the largest legal transfer must fit. A frame over the cap
// is refused by the scanner, which kills the connection, so a large push
// would fail as "broken pipe": a network fault, apparently, rather than a
// limit. The cap must stay above the base64 expansion of MaxTransferBytes.
func TestMaxFrameFitsLargestTransfer(t *testing.T) {
	envelope := int64(base64.StdEncoding.EncodedLen(MaxTransferBytes)) + 4096
	if MaxFrameBytes <= envelope {
		t.Errorf("MaxFrameBytes = %d, must exceed a max-size transfer frame (%d bytes: base64 of %d plus envelope); "+
			"undersizing it does not produce a size error, it drops the connection",
			MaxFrameBytes, envelope, MaxTransferBytes)
	}
}

// The end-to-end proof of the same thing: a push-sized body survives a real
// encode/decode round trip.
func TestDecoderCarriesAMultiMegabyteBody(t *testing.T) {
	body := bytes.Repeat([]byte{0xAB}, 6<<20)
	var buf bytes.Buffer
	if err := NewEncoder(&buf).Encode(&Request{Op: OpPush, Path: "/etc/app.conf", Data: body}); err != nil {
		t.Fatalf("encode: %v", err)
	}

	var got Request
	if err := NewDecoder(&buf).Decode(&got); err != nil {
		t.Fatalf("decode a %d-byte body: %v", len(body), err)
	}
	if !bytes.Equal(got.Data, body) {
		t.Errorf("round trip changed the payload: got %d bytes, want %d", len(got.Data), len(body))
	}
}

// A frame beyond the ceiling must still fail rather than allocate without
// bound — the cap is a memory guard as much as a compatibility one.
func TestDecoderRefusesAnOversizedFrame(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString(strings.Repeat("x", MaxFrameBytes+1))
	buf.WriteByte('\n')

	var got Request
	if err := NewDecoder(&buf).Decode(&got); err == nil {
		t.Error("decoding a frame past MaxFrameBytes should fail, not grow the buffer without limit")
	}
}
