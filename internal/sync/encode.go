package sync

import (
	"bytes"
	"encoding/json"
)

// encode marshals without HTML escaping. Dead letter payloads carry issue
// bodies and HTML descriptions, and escaping every bracket makes them unusable
// when someone has to read one.
func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
