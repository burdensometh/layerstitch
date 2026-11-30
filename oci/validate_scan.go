package oci

import (
	"bytes"
	"fmt"
	"unicode/utf8"
)

// This file provides a zero-allocation structural validator used in place of
// validateObject's encoding/json token walk. It parses from the raw bytes and
// preserves the observable contract of the original implementation: UTF-8
// input, a single top-level object, bounded nesting, no trailing data, and
// duplicate-key rejection at every object level. Key names stay as
// source-backed byte spans, so valid documents allocate nothing.

const maxObjectKeys = 4096

// validateStructure is the allocation-free equivalent of validateObject. It
// returns ErrInvalid-wrapped errors for malformed documents, matching the
// outer wrapping applied by callers.
func validateStructure(data []byte) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("%w: metadata is not UTF-8", ErrInvalid)
	}
	s := &jsonScan{data: data}
	if err := s.skipSpace(); err != nil {
		return err
	}
	if s.data[s.pos] != '{' {
		return fmt.Errorf("expected metadata object")
	}
	if err := validateScanValue(s, 0); err != nil {
		return err
	}
	if err := s.skipSpace(); err == nil {
		return fmt.Errorf("extra data after metadata")
	}
	return nil
}

// keySpan records one object key as a byte range in the source document.
type keySpan struct {
	start int
	end   int
}

func validateScanValue(s *jsonScan, depth int) error {
	if depth > maxJSONDepth {
		return fmt.Errorf("metadata nesting exceeds %d levels", maxJSONDepth)
	}
	if err := s.skipSpace(); err != nil {
		return err
	}
	switch s.data[s.pos] {
	case '{':
		s.pos++
		var keys [16]keySpan
		var extra []keySpan
		count := 0
		if err := s.skipSpace(); err != nil {
			return err
		}
		if s.data[s.pos] == '}' {
			s.pos++
			return nil
		}
		for {
			keyStart := s.pos
			key, err := s.readStringBytes()
			if err != nil {
				return err
			}
			keyEnd := s.pos
			for i := 0; i < count; i++ {
				var seen keySpan
				if i < len(keys) {
					seen = keys[i]
				} else {
					seen = extra[i-len(keys)]
				}
				if bytes.Equal(s.data[seen.start:seen.end], s.data[keyStart:keyEnd]) {
					return fmt.Errorf("duplicate metadata field %q at byte %d", string(key), keyStart)
				}
			}
			if count < len(keys) {
				keys[count] = keySpan{start: keyStart, end: keyEnd}
			} else {
				if count == len(keys) {
					extra = make([]keySpan, 0, 16)
				}
				if count-len(keys) >= maxObjectKeys {
					return fmt.Errorf("object has too many fields")
				}
				extra = append(extra, keySpan{start: keyStart, end: keyEnd})
			}
			count++
			if err := s.expectColon(); err != nil {
				return err
			}
			if err := validateScanValue(s, depth+1); err != nil {
				return err
			}
			if err := s.skipSpace(); err != nil {
				return err
			}
			switch s.data[s.pos] {
			case ',':
				s.pos++
				if err := s.skipSpace(); err != nil {
					return err
				}
			case '}':
				s.pos++
				return nil
			default:
				return fmt.Errorf("invalid character %q in object", s.data[s.pos])
			}
		}
	case '[':
		s.pos++
		if err := s.skipSpace(); err != nil {
			return err
		}
		if s.data[s.pos] == ']' {
			s.pos++
			return nil
		}
		for {
			if err := validateScanValue(s, depth+1); err != nil {
				return err
			}
			if err := s.skipSpace(); err != nil {
				return err
			}
			switch s.data[s.pos] {
			case ',':
				s.pos++
				if err := s.skipSpace(); err != nil {
					return err
				}
			case ']':
				s.pos++
				return nil
			default:
				return fmt.Errorf("invalid character %q in array", s.data[s.pos])
			}
		}
	case '"':
		_, err := s.readStringBytes()
		return err
	case 't':
		return s.readLiteral("true")
	case 'f':
		return s.readLiteral("false")
	case 'n':
		return s.readLiteral("null")
	default:
		return s.readNumber()
	}
}
