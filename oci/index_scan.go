package oci

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"unicode/utf8"
)

// This file streams OCI index documents one manifest member at a time so that
// selecting one platform from a wide index does not decode, allocate, or
// validate hundreds of descriptors that the platform prefilter rejects.
//
// jsonScan is a small forward-only tokenizer over the raw bytes that performs
// the same structural checks as validateObject (UTF-8, nesting limit,
// duplicate keys, single document, no trailing data) and the index schema
// checks of DecodeIndex. Rejected members are skipped by brace counting and
// cost no heap allocations; a surviving member is fully read by
// streamFullDescriptor, which applies the same required-size check and
// Descriptor.Validate semantics as Descriptor.UnmarshalJSON.

const (
	indexKeySchemaVersion uint16 = 1 << iota
	indexKeyMediaType
	indexKeyManifests
	indexKeyAnnotations
)

const (
	descKeyMediaType uint16 = 1 << iota
	descKeyDigest
	descKeySize
	descKeyPlatform
	descKeyAnnotations
)

const (
	platformKeyOS uint16 = 1 << iota
	platformKeyArchitecture
	platformKeyVariant
)

func indexKeyBit(name string) uint16 {
	return indexKeyBitBytes([]byte(name))
}

func indexKeyBitBytes(name []byte) uint16 {
	switch len(name) {
	case 9:
		if string(name) == "mediaType" {
			return indexKeyMediaType
		}
		if string(name) == "manifests" {
			return indexKeyManifests
		}
	case 11:
		if string(name) == "annotations" {
			return indexKeyAnnotations
		}
	case 13:
		if string(name) == "schemaVersion" {
			return indexKeySchemaVersion
		}
	}
	return 0
}

func descriptorKeyBit(name string) uint16 {
	return descriptorKeyBitBytes([]byte(name))
}

// descriptorKeyBitBytes avoids materializing a string for the hot prefilter
// path. Length-gated byte comparisons against constants allocate nothing.
func descriptorKeyBitBytes(name []byte) uint16 {
	switch len(name) {
	case 4:
		if string(name) == "size" {
			return descKeySize
		}
	case 6:
		if string(name) == "digest" {
			return descKeyDigest
		}
	case 8:
		if string(name) == "platform" {
			return descKeyPlatform
		}
	case 9:
		if string(name) == "mediaType" {
			return descKeyMediaType
		}
	case 11:
		if string(name) == "annotations" {
			return descKeyAnnotations
		}
	}
	return 0
}

func platformKeyBit(name string) uint16 {
	return platformKeyBitBytes([]byte(name))
}

func platformKeyBitBytes(name []byte) uint16 {
	switch len(name) {
	case 2:
		if string(name) == "os" {
			return platformKeyOS
		}
	case 7:
		if string(name) == "variant" {
			return platformKeyVariant
		}
	case 12:
		if string(name) == "architecture" {
			return platformKeyArchitecture
		}
	}
	return 0
}

type jsonScan struct {
	data  []byte
	pos   int
	depth int
}

func (s *jsonScan) skipSpace() error {
	for s.pos < len(s.data) {
		switch s.data[s.pos] {
		case ' ', '\t', '\n', '\r':
			s.pos++
		default:
			return nil
		}
	}
	return io.ErrUnexpectedEOF
}

func (s *jsonScan) readLiteral(lit string) error {
	if s.pos+len(lit) > len(s.data) || string(s.data[s.pos:s.pos+len(lit)]) != lit {
		return fmt.Errorf("invalid JSON literal near offset %d", s.pos)
	}
	s.pos += len(lit)
	return nil
}

func (s *jsonScan) readNumber() error {
	start := s.pos
	if s.pos < len(s.data) && s.data[s.pos] == '-' {
		s.pos++
	}
	digits := false
	for s.pos < len(s.data) && s.data[s.pos] >= '0' && s.data[s.pos] <= '9' {
		digits = true
		s.pos++
	}
	if s.pos < len(s.data) && s.data[s.pos] == '.' {
		s.pos++
		for s.pos < len(s.data) && s.data[s.pos] >= '0' && s.data[s.pos] <= '9' {
			s.pos++
			digits = true
		}
	}
	if s.pos < len(s.data) && (s.data[s.pos] == 'e' || s.data[s.pos] == 'E') {
		s.pos++
		if s.pos < len(s.data) && (s.data[s.pos] == '+' || s.data[s.pos] == '-') {
			s.pos++
		}
		for s.pos < len(s.data) && s.data[s.pos] >= '0' && s.data[s.pos] <= '9' {
			s.pos++
			digits = true
		}
	}
	if !digits {
		return fmt.Errorf("invalid JSON number near offset %d", start)
	}
	return nil
}

// readString consumes a quoted string and returns its decoded text.
func (s *jsonScan) readString() (string, error) {
	value, err := s.readStringBytes()
	if err != nil {
		return "", err
	}
	return string(value), nil
}

// readStringBytes returns the decoded string content. When the value has no
// escape sequences the returned slice aliases the source document and no
// allocation occurs; escaped strings fall back to encoding/json. Callers must
// not retain an unescaped slice beyond an immediate comparison.
func (s *jsonScan) readStringBytes() ([]byte, error) {
	if s.pos >= len(s.data) || s.data[s.pos] != '"' {
		return nil, fmt.Errorf("expected JSON string near offset %d", s.pos)
	}
	i := s.pos + 1
	for i < len(s.data) {
		c := s.data[i]
		switch {
		case c == '"':
			raw := s.data[s.pos : i+1]
			s.pos = i + 1
			if bytes.IndexByte(raw, '\\') < 0 {
				return raw[1 : len(raw)-1], nil
			}
			var decoded string
			if err := json.Unmarshal(raw, &decoded); err != nil {
				return nil, err
			}
			return []byte(decoded), nil
		case c == '\\':
			if i+1 >= len(s.data) {
				return nil, io.ErrUnexpectedEOF
			}
			switch s.data[i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i += 2
			case 'u':
				if i+6 > len(s.data) {
					return nil, io.ErrUnexpectedEOF
				}
				for j := i + 2; j < i+6; j++ {
					hex := s.data[j]
					if !((hex >= '0' && hex <= '9') || (hex >= 'a' && hex <= 'f') || (hex >= 'A' && hex <= 'F')) {
						return nil, fmt.Errorf("invalid unicode escape near offset %d", i)
					}
				}
				i += 6
			default:
				return nil, fmt.Errorf("invalid escape sequence near offset %d", i)
			}
		case c < 0x20:
			return nil, fmt.Errorf("invalid control character in string near offset %d", i)
		default:
			i++
		}
	}
	return nil, io.ErrUnexpectedEOF
}

// skipValue advances past any JSON value starting at the current position,
// honoring strings and nesting. It keeps everything on the stack.
func (s *jsonScan) skipValue() error {
	if err := s.skipSpace(); err != nil {
		return err
	}
	s.depth++
	if s.depth > maxJSONDepth {
		return fmt.Errorf("metadata nesting exceeds %d levels", maxJSONDepth)
	}
	defer func() { s.depth-- }()
	switch s.data[s.pos] {
	case '"':
		_, err := s.readStringBytes()
		return err
	case '{':
		s.pos++
		if err := s.skipSpace(); err != nil {
			return err
		}
		if s.data[s.pos] == '}' {
			s.pos++
			return nil
		}
		for {
			if _, err := s.readStringBytes(); err != nil {
				return err
			}
			if err := s.expectColon(); err != nil {
				return err
			}
			if err := s.skipValue(); err != nil {
				return err
			}
			if err := s.skipSpace(); err != nil {
				return err
			}
			switch s.data[s.pos] {
			case ',':
				s.pos++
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
			if err := s.skipValue(); err != nil {
				return err
			}
			if err := s.skipSpace(); err != nil {
				return err
			}
			switch s.data[s.pos] {
			case ',':
				s.pos++
			case ']':
				s.pos++
				return nil
			default:
				return fmt.Errorf("invalid character %q in array", s.data[s.pos])
			}
		}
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

func (s *jsonScan) expectColon() error {
	if err := s.skipSpace(); err != nil {
		return err
	}
	if s.pos >= len(s.data) || s.data[s.pos] != ':' {
		return fmt.Errorf("expected colon near offset %d", s.pos)
	}
	s.pos++
	return s.skipSpace()
}

// objectEnd returns the offset just past the object beginning at start by
// brace counting with string awareness.
func objectEnd(data []byte, start int) (int, error) {
	depth := 0
	for i := start; i < len(data); i++ {
		switch data[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i + 1, nil
			}
		case '"':
			i++
			for i < len(data) {
				if data[i] == '\\' {
					i++
				} else if data[i] == '"' {
					break
				}
				i++
			}
		}
	}
	return 0, io.ErrUnexpectedEOF
}

// memberHead holds only the prefilter fields of an index member. The slices
// alias the source document and are consumed immediately, so a rejected member
// performs no heap allocations.
type memberHead struct {
	mediaType   []byte
	platform    platformHead
	hasPlatform bool
}

// scanMemberHead extracts the media type and platform from a descriptor span.
// All other values are skipped generically and string comparisons run against
// source-backed byte slices, so a rejected member performs no heap
// allocations.
func scanMemberHead(data []byte, span [2]int) (memberHead, error) {
	s := &jsonScan{data: data[span[0]:span[1]]}
	if err := s.skipSpace(); err != nil || s.data[s.pos] != '{' {
		return memberHead{}, fmt.Errorf("index manifest member must be an object")
	}
	s.pos++
	var bits uint16
	var head memberHead
	if err := s.skipSpace(); err != nil {
		return memberHead{}, err
	}
	if s.data[s.pos] == '}' {
		return head, nil
	}
	for {
		key, err := s.readStringBytes()
		if err != nil {
			return memberHead{}, err
		}
		if err := s.expectColon(); err != nil {
			return memberHead{}, err
		}
		bit := descriptorKeyBitBytes(key)
		if bit != 0 && bits&bit != 0 {
			return memberHead{}, fmt.Errorf("%w: duplicate metadata field %q", ErrInvalid, string(key))
		}
		if bit != 0 {
			bits |= bit
		}
		switch bit {
		case descKeyMediaType:
			value, err := s.readStringBytes()
			if err != nil {
				return memberHead{}, err
			}
			head.mediaType = value
		case descKeyPlatform:
			if s.data[s.pos] != '{' {
				return memberHead{}, fmt.Errorf("%w: descriptor platform must be an object", ErrInvalid)
			}
			platform, err := scanPlatformHead(s)
			if err != nil {
				return memberHead{}, err
			}
			head.platform = platform
			head.hasPlatform = true
		default:
			if err := s.skipValue(); err != nil {
				return memberHead{}, err
			}
		}
		if err := s.skipSpace(); err != nil {
			return memberHead{}, err
		}
		switch s.data[s.pos] {
		case ',':
			s.pos++
			if err := s.skipSpace(); err != nil {
				return memberHead{}, err
			}
		case '}':
			return head, nil
		default:
			return memberHead{}, fmt.Errorf("invalid character %q in descriptor", s.data[s.pos])
		}
	}
}

// platformHead mirrors Platform with source-backed byte slices so the
// prefilter path allocates nothing. It is converted to a Platform only for a
// member that actually survives.
type platformHead struct {
	os           []byte
	architecture []byte
	variant      []byte
}

func scanPlatformHead(s *jsonScan) (platformHead, error) {
	s.pos++ // opening brace
	var bits uint16
	var p platformHead
	if err := s.skipSpace(); err != nil {
		return platformHead{}, err
	}
	if s.data[s.pos] == '}' {
		s.pos++
		return p, nil
	}
	for {
		key, err := s.readStringBytes()
		if err != nil {
			return platformHead{}, err
		}
		if err := s.expectColon(); err != nil {
			return platformHead{}, err
		}
		bit := platformKeyBitBytes(key)
		if bit != 0 && bits&bit != 0 {
			return platformHead{}, fmt.Errorf("%w: duplicate metadata field %q", ErrInvalid, string(key))
		}
		if bit != 0 {
			bits |= bit
		}
		value, err := s.readStringBytes()
		if err != nil {
			return platformHead{}, err
		}
		switch bit {
		case platformKeyOS:
			p.os = value
		case platformKeyArchitecture:
			p.architecture = value
		case platformKeyVariant:
			p.variant = value
		}
		if err := s.skipSpace(); err != nil {
			return platformHead{}, err
		}
		switch s.data[s.pos] {
		case ',':
			s.pos++
			if err := s.skipSpace(); err != nil {
				return platformHead{}, err
			}
		case '}':
			s.pos++
			return p, nil
		default:
			return platformHead{}, fmt.Errorf("invalid character %q in platform", s.data[s.pos])
		}
	}
}

func (p platformHead) matches(want Platform) bool {
	return string(p.os) == want.OS && string(p.architecture) == want.Architecture &&
		(want.Variant == "" || len(p.variant) == 0 || string(p.variant) == want.Variant)
}

func (p platformHead) platform() Platform {
	return Platform{OS: string(p.os), Architecture: string(p.architecture), Variant: string(p.variant)}
}

// streamFullDescriptor decodes a surviving index member through the same
// scanner rather than encoding/json. The structural walk already validated
// the bytes, so this avoids a second checkValid pass while preserving the
// Descriptor.UnmarshalJSON contract: required size and Descriptor.Validate.
func streamFullDescriptor(data []byte, span [2]int) (Descriptor, error) {
	s := &jsonScan{data: data[span[0]:span[1]]}
	if err := s.skipSpace(); err != nil || s.data[s.pos] != '{' {
		return Descriptor{}, fmt.Errorf("index manifest member must be an object")
	}
	s.pos++
	var bits uint16
	desc := Descriptor{}
	var size *int64
	if err := s.skipSpace(); err != nil {
		return Descriptor{}, err
	}
	if s.data[s.pos] == '}' {
		return Descriptor{}, fmt.Errorf("%w: descriptor is missing size", ErrInvalid)
	}
	for {
		key, err := s.readStringBytes()
		if err != nil {
			return Descriptor{}, err
		}
		if err := s.expectColon(); err != nil {
			return Descriptor{}, err
		}
		bit := descriptorKeyBitBytes(key)
		if bit != 0 && bits&bit != 0 {
			return Descriptor{}, fmt.Errorf("%w: duplicate metadata field %q", ErrInvalid, string(key))
		}
		if bit != 0 {
			bits |= bit
		}
		switch bit {
		case descKeyMediaType:
			value, err := s.readString()
			if err != nil {
				return Descriptor{}, err
			}
			desc.MediaType = value
		case descKeyDigest:
			value, err := s.readString()
			if err != nil {
				return Descriptor{}, err
			}
			desc.Digest = Digest(value)
		case descKeySize:
			start := s.pos
			if err := s.readNumber(); err != nil {
				return Descriptor{}, fmt.Errorf("%w: descriptor size: %w", ErrInvalid, err)
			}
			parsed, err := json.Number(s.data[start:s.pos]).Int64()
			if err != nil {
				return Descriptor{}, fmt.Errorf("%w: descriptor size: %w", ErrInvalid, err)
			}
			size = &parsed
			desc.Size = parsed
		case descKeyPlatform:
			if s.data[s.pos] != '{' {
				return Descriptor{}, fmt.Errorf("%w: descriptor platform must be an object", ErrInvalid)
			}
			head, err := scanPlatformHead(s)
			if err != nil {
				return Descriptor{}, err
			}
			platform := head.platform()
			desc.Platform = &platform
		case descKeyAnnotations:
			if s.data[s.pos] != '{' {
				return Descriptor{}, fmt.Errorf("%w: descriptor annotations must be an object", ErrInvalid)
			}
			annotations, err := scanAnnotations(s)
			if err != nil {
				return Descriptor{}, err
			}
			desc.Annotations = annotations
		default:
			if err := s.skipValue(); err != nil {
				return Descriptor{}, err
			}
		}
		if err := s.skipSpace(); err != nil {
			return Descriptor{}, err
		}
		switch s.data[s.pos] {
		case ',':
			s.pos++
			if err := s.skipSpace(); err != nil {
				return Descriptor{}, err
			}
		case '}':
			if size == nil {
				return Descriptor{}, fmt.Errorf("%w: descriptor is missing size", ErrInvalid)
			}
			if err := desc.Validate(); err != nil {
				return Descriptor{}, err
			}
			return desc, nil
		default:
			return Descriptor{}, fmt.Errorf("invalid character %q in descriptor", s.data[s.pos])
		}
	}
}

// scanAnnotations reads a string-to-string annotation object, honoring
// duplicate-key detection exactly like encoding/json on a map.
func scanAnnotations(s *jsonScan) (map[string]string, error) {
	s.pos++ // opening brace
	annotations := make(map[string]string)
	if err := s.skipSpace(); err != nil {
		return nil, err
	}
	if s.data[s.pos] == '}' {
		s.pos++
		return annotations, nil
	}
	for {
		key, err := s.readString()
		if err != nil {
			return nil, err
		}
		if err := s.expectColon(); err != nil {
			return nil, err
		}
		if _, exists := annotations[key]; exists {
			return nil, fmt.Errorf("%w: duplicate metadata field %q", ErrInvalid, "annotations."+key)
		}
		value, err := s.readString()
		if err != nil {
			return nil, err
		}
		annotations[key] = value
		if err := s.skipSpace(); err != nil {
			return nil, err
		}
		switch s.data[s.pos] {
		case ',':
			s.pos++
			if err := s.skipSpace(); err != nil {
				return nil, err
			}
		case '}':
			s.pos++
			return annotations, nil
		default:
			return nil, fmt.Errorf("invalid character %q in annotations", s.data[s.pos])
		}
	}
}

// scanIndexMembers validates an index document while yielding its manifest
// members in document order. Members that cannot match the requested platform
// are skipped by brace counting and never fully decoded, so selecting one
// platform from a wide index allocates only for the surviving candidates.
func scanIndexMembers(data []byte, platform Platform, yield func(Descriptor) error) error {
	if len(data) > MaxMetadata {
		return fmt.Errorf("%w: metadata is too large", ErrInvalid)
	}
	if !utf8.Valid(data) {
		return fmt.Errorf("%w: metadata is not UTF-8", ErrInvalid)
	}
	s := &jsonScan{data: data}
	if err := s.skipSpace(); err != nil || s.data[s.pos] != '{' {
		return fmt.Errorf("%w: expected metadata object", ErrInvalid)
	}
	s.pos++
	s.depth = 1
	var bits uint16
	var schemaVersion int
	haveSchema := false
	mediaType := ""
	sawManifests := false
	if err := s.skipSpace(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if s.data[s.pos] == '}' {
		return fmt.Errorf("%w: OCI index schema", ErrInvalid)
	}
	for s.data[s.pos] != '}' {
		key, err := s.readStringBytes()
		if err != nil {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if err := s.expectColon(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		bit := indexKeyBitBytes(key)
		if bit != 0 && bits&bit != 0 {
			return fmt.Errorf("%w: duplicate metadata field %q", ErrInvalid, string(key))
		}
		if bit != 0 {
			bits |= bit
		}
		switch bit {
		case indexKeySchemaVersion:
			start := s.pos
			if err := s.readNumber(); err != nil {
				return fmt.Errorf("%w: index schemaVersion: %w", ErrInvalid, err)
			}
			number, err := json.Number(data[start:s.pos]).Int64()
			if err != nil {
				return fmt.Errorf("%w: index schemaVersion: %w", ErrInvalid, err)
			}
			schemaVersion = int(number)
			haveSchema = true
		case indexKeyMediaType:
			value, err := s.readStringBytes()
			if err != nil {
				return fmt.Errorf("%w: %w", ErrInvalid, err)
			}
			mediaType = string(value)
		case indexKeyManifests:
			sawManifests = true
			if s.data[s.pos] != '[' {
				return fmt.Errorf("%w: index manifests must be an array", ErrInvalid)
			}
			s.pos++
			if err := s.skipSpace(); err != nil {
				return fmt.Errorf("%w: %w", ErrInvalid, err)
			}
			for s.data[s.pos] != ']' {
				if s.data[s.pos] != '{' {
					return fmt.Errorf("%w: index manifest member must be an object", ErrInvalid)
				}
				start := s.pos
				end, err := objectEnd(data, start)
				if err != nil {
					return fmt.Errorf("%w: %w", ErrInvalid, err)
				}
				head, err := scanMemberHead(data, [2]int{start, end})
				if err != nil {
					return fmt.Errorf("%w: %w", ErrInvalid, err)
				}
				s.pos = end
				live := string(head.mediaType) == IndexType || string(head.mediaType) == ManifestType
				if live && head.hasPlatform && !head.platform.matches(platform) {
					live = false
				}
				if live {
					desc, err := streamFullDescriptor(data, [2]int{start, end})
					if err != nil {
						return err
					}
					if err := yield(desc); err != nil {
						return err
					}
				}
				if err := s.skipSpace(); err != nil {
					return fmt.Errorf("%w: %w", ErrInvalid, err)
				}
				switch s.data[s.pos] {
				case ',':
					s.pos++
					if err := s.skipSpace(); err != nil {
						return fmt.Errorf("%w: %w", ErrInvalid, err)
					}
				case ']':
				default:
					return fmt.Errorf("%w: malformed manifests array", ErrInvalid)
				}
			}
			s.pos++ // consume ']'
		default:
			if err := s.skipValue(); err != nil {
				return fmt.Errorf("%w: %w", ErrInvalid, err)
			}
		}
		if err := s.skipSpace(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		switch s.data[s.pos] {
		case ',':
			s.pos++
			if err := s.skipSpace(); err != nil {
				return fmt.Errorf("%w: %w", ErrInvalid, err)
			}
		case '}':
			s.pos++
			if err := s.skipSpace(); err == nil {
				return fmt.Errorf("%w: extra data after metadata", ErrInvalid)
			}
			if !haveSchema || !sawManifests || schemaVersion != 2 || mediaType != "" && mediaType != IndexType {
				return fmt.Errorf("%w: OCI index schema", ErrInvalid)
			}
			return nil
		default:
			return fmt.Errorf("%w: malformed index object", ErrInvalid)
		}
	}
	return fmt.Errorf("%w: malformed index object", ErrInvalid)
}
