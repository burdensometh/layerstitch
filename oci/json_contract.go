package oci

import (
	"bytes"
	"encoding/json"
	"fmt"
)

const maxJSONDepth = 96

// validateObject keeps descriptor parsing deterministic for image sources with
// loose field ordering. Unrelated extension fields remain readable. The
// structural walk runs over the raw bytes without allocating; error messages
// stay wrapped in ErrInvalid to preserve the frozen contract.
func validateObject(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("%w: expected metadata object", ErrInvalid)
	}
	if err := validateStructure(data); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return nil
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
