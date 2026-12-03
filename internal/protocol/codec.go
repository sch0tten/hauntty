package protocol

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
)

// Encoder writes line-delimited JSON messages. It is safe for concurrent use:
// each Encode marshals into a single buffer and writes it under a mutex, so
// frames from different goroutines (e.g. a command monitor and the connection
// request loop sharing one socket) never interleave at the byte level.
type Encoder struct {
	mu sync.Mutex
	w  io.Writer
}

// NewEncoder returns an Encoder that writes frames to w.
func NewEncoder(w io.Writer) *Encoder {
	return &Encoder{w: w}
}

// Encode writes v as one frame: its JSON on a single line.
func (e *Encoder) Encode(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	data = append(data, '\n')

	e.mu.Lock()
	defer e.mu.Unlock()
	_, err = e.w.Write(data)
	return err
}

// MaxFrameBytes is the largest single line the decoder will accept. It must
// exceed the biggest legal frame, which is a push/pull body: MaxTransferBytes
// base64-encoded (+33%) inside a JSON envelope. Sizing it below that does not
// produce a size error — the scanner refuses the token, the connection dies,
// and the caller sees "broken pipe", which reads as a network fault rather
// than as a limit. A 1 MB cap made every transfer over ~750 KiB fail that way
// while push advertised 16 MiB.
const MaxFrameBytes = 32 << 20

// Decoder reads line-delimited JSON messages. The read buffer starts small and
// grows on demand up to MaxFrameBytes, so an idle connection costs 64 KiB and
// only an actual large transfer allocates.
type Decoder struct {
	scanner *bufio.Scanner
}

// NewDecoder returns a Decoder that reads frames from r.
func NewDecoder(r io.Reader) *Decoder {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), MaxFrameBytes)
	return &Decoder{scanner: scanner}
}

// Decode reads the next frame into v. It returns io.EOF when the peer has
// closed the connection, and the scanner's error for a frame over
// MaxFrameBytes.
func (d *Decoder) Decode(v any) error {
	if !d.scanner.Scan() {
		if err := d.scanner.Err(); err != nil {
			return err
		}
		return io.EOF
	}
	return json.Unmarshal(d.scanner.Bytes(), v)
}

// SendRequest sends a request on a connection and returns the response.
func SendRequest(conn net.Conn, req *Request) (*Response, error) {
	enc := NewEncoder(conn)
	dec := NewDecoder(conn)

	if err := enc.Encode(req); err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}

	var resp Response
	if err := dec.Decode(&resp); err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	return &resp, nil
}
