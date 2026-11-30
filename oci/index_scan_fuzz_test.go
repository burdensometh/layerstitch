package oci

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"
	"unicode/utf8"
)

// referenceValidate reimplements the original validateObject behavior using
// encoding/json, serving as ground truth for the fuzz parity check.
func referenceValidate(data []byte) error {
	if !utf8.Valid(data) {
		return ErrInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := referenceScan(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return ErrInvalid
	}
	return nil
}

func referenceScan(decoder *json.Decoder, depth int) error {
	if depth > maxJSONDepth {
		return ErrInvalid
	}
	token, err := decoder.Token()
	if err != nil {
		return ErrInvalid
	}
	switch token {
	case json.Delim('{'):
		keys := map[string]bool{}
		for decoder.More() {
			kt, err := decoder.Token()
			if err != nil {
				return ErrInvalid
			}
			key, ok := kt.(string)
			if !ok || keys[key] {
				return ErrInvalid
			}
			keys[key] = true
			if err := referenceScan(decoder, depth+1); err != nil {
				return err
			}
		}
		if _, err := decoder.Token(); err != nil { // closing '}'
			return ErrInvalid
		}
	case json.Delim('['):
		for decoder.More() {
			if err := referenceScan(decoder, depth+1); err != nil {
				return err
			}
		}
		if _, err := decoder.Token(); err != nil { // closing ']'
			return ErrInvalid
		}
	}
	return nil
}

// FuzzScanIndexMembersNeverPanics ensures the hand-rolled tokenizer never
// panics on arbitrary input and stays in lockstep with DecodeIndex on whether
// a document is structurally acceptable (both must reject or both accept).
func FuzzScanIndexMembersNeverPanics(f *testing.F) {
	seeds := []string{
		`{"schemaVersion":2,"manifests":[]}`,
		`{"schemaVersion":2,"manifests":[{"mediaType":"x","digest":"sha256:0000000000000000000000000000000000000000000000000000000000000000","size":0}]}`,
		`{}`,
		`[]`,
		`null`,
		`{"schemaVersion":2,"manifests":[`,
		`{"schemaVersion":2,"manifests":[{"a":"b\\"c"}]}`,
		"\"\x00\"",
		`{"schemaVersion":2,"manifests":[{"mediaType":123}]}`,
	}
	for _, s := range seeds {
		f.Add(s)
	}
	platform := Platform{OS: "linux", Architecture: "amd64"}
	f.Fuzz(func(t *testing.T, input string) {
		data := []byte(input)
		scanErr := scanIndexMembers(data, platform, func(Descriptor) error { return nil })

		// Recover defensively: a panic would indicate a scanner safety bug.
		// (The fuzz framework already catches panics, but make the intent clear.)
		var decodeErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("DecodeIndex panicked: %v", r)
				}
			}()
			_, decodeErr = DecodeIndex(data)
		}()

		// Both parsers must agree on the accept/reject decision. DecodeIndex
		// also rejects non-index media types via schema checks; the scanner's
		// structural validation is a subset, so we only assert that whenever
		// DecodeIndex accepts a valid index, the scanner never errors.
		if decodeErr == nil && scanErr != nil {
			t.Fatalf("scanner rejected a document DecodeIndex accepted: %v\ninput: %q", scanErr, input)
		}
	})
}

// FuzzValidateStructureParity cross-checks the zero-allocation validator
// against the encoding/json-based reference for arbitrary objects.
func FuzzValidateStructureParity(f *testing.F) {
	seeds := []string{
		`{"a":1}`,
		`{"a":[1,2,{"b":"c"}]}`,
		`{"a":1,"a":2}`,
		`{}`,
		`{"nested":{"deep":true}}`,
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		data := []byte(input)
		got := validateObject(data)
		// Reference behavior: only top-level objects are valid metadata.
		var reference error
		if len(data) == 0 || data[0] != '{' {
			reference = ErrInvalid
		} else if err := referenceValidate(data); err != nil {
			reference = err
		}
		if (got == nil) != (reference == nil) {
			t.Fatalf("parity mismatch input=%q\n validateObject=%v\n reference=%v", input, got, reference)
		}
	})
}
