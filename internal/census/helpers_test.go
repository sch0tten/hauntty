package census

import (
	"bytes"
	"encoding/json"
	"errors"
)

// marshalNoEscape is JSON as the client prints it: no HTML escaping, no
// trailing newline.
func marshalNoEscape(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// hintOf is the hint of a census error ("" when err is not one).
func hintOf(err error) string {
	var ce *Error
	if errors.As(err, &ce) {
		return ce.Hint
	}
	return ""
}
