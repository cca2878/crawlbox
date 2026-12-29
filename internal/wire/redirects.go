package wire

import (
	"bytes"
	"encoding/json"
	"errors"
)

// Fail closed on explicit null. A nil slice represents a missing field only.
func (r *Redirects) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("redirects must be an array")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode((*[]Redirect)(r))
}

// IsZero keeps an explicit empty list when the source is written back to YAML.
func (r Redirects) IsZero() bool { return r == nil }
