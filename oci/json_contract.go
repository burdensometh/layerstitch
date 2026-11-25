package oci

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"unicode/utf8"
)

const maxJSONDepth = 96

// validateObject keeps descriptor parsing deterministic for image sources with
// loose field ordering. Unrelated extension fields remain readable.
func validateObject(data []byte) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("%w: metadata is not UTF-8", ErrInvalid)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("%w: expected metadata object", ErrInvalid)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := scanValue(decoder, 0); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return fmt.Errorf("%w: extra data after metadata", ErrInvalid)
	}
	return nil
}

func scanValue(decoder *json.Decoder, depth int) error {
	if depth > maxJSONDepth {
		return fmt.Errorf("metadata nesting exceeds %d levels", maxJSONDepth)
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		keys := map[string]bool{}
		for decoder.More() {
			token, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := token.(string)
			if !ok {
				return fmt.Errorf("expected metadata field")
			}
			if keys[key] {
				return fmt.Errorf("duplicate metadata field %q at byte %d", key, decoder.InputOffset())
			}
			keys[key] = true
			if err := scanValue(decoder, depth+1); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for decoder.More() {
			if err := scanValue(decoder, depth+1); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = decoder.Token()
	return err
}

// UnmarshalJSON distinguishes an explicitly zero-length object from a
// descriptor that omitted the required size property.
func (d *Descriptor) UnmarshalJSON(data []byte) error {
	type descriptor Descriptor
	var wire struct {
		descriptor
		Size *int64 `json:"size"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Size == nil {
		return fmt.Errorf("%w: descriptor is missing size", ErrInvalid)
	}
	*d = Descriptor(wire.descriptor)
	d.Size = *wire.Size
	return d.Validate()
}
