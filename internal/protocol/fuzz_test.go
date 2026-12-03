package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"
)

// FuzzDecodeRequest feeds the decoder arbitrary bytes, as a peer on the socket
// can. It must never panic, and a request it accepts must survive a second
// trip through the codec unchanged.
//
//	go test ./protocol -run '^$' -fuzz FuzzDecodeRequest -fuzztime 30s
func FuzzDecodeRequest(f *testing.F) {
	for _, seed := range []string{
		`{"op":"exec","sid":"0a1b2c3d","cmd":"echo hi"}`,
		`{"op":"read","seq":1,"stream":"stdout","offset":0,"limit":10}`,
		`{"op":"read","seq":-1,"stream":"../../x","offset":-1}`,
		`{"op":"push","path":"/tmp/x","data":"aGk=","mode":420}`,
		`{"op":"list"}` + "\n" + `{"op":"lease","client":"x"}`,
		`{"op":1}`, `[]`, `null`, `{`, "\n\n", "\x00\xff",
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		dec := NewDecoder(bytes.NewReader(data))
		for range 64 {
			var req Request
			err := dec.Decode(&req)
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				continue // a malformed frame is an error, never a crash
			}
			first, err := json.Marshal(&req)
			if err != nil {
				t.Fatalf("an accepted request does not marshal: %v", err)
			}
			var again Request
			if err := json.Unmarshal(first, &again); err != nil {
				t.Fatalf("re-decoding an encoded request: %v", err)
			}
			second, err := json.Marshal(&again)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(first, second) {
				t.Fatalf("request changed across the codec:\n%s\n%s", first, second)
			}
		}
	})
}
