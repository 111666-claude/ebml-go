// Copyright 2026 The ebml-go authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package ebml

import (
	"bytes"
	"io"
	"testing"

	"github.com/at-wat/ebml-go/internal/errs"
)

// unknownInner is the body of an EBML master with known children plus an
// `ebml:",unknown"` holder. Field order is A, holder, B so the anchor index
// computed on unmarshal matches the struct index used on marshal.
type unknownInner struct {
	A       uint64           `ebml:"EBMLVersion"`
	Unknown []UnknownElement `ebml:",unknown"`
	B       string           `ebml:"EBMLDocType"`
}

// unknownWrapper wraps the body in the top-level EBML master.
type unknownWrapper struct {
	Header unknownInner `ebml:"EBML"`
}

// wrapEBML wraps a body in an EBML master element.
func wrapEBML(inner []byte) []byte {
	return wrapEBMLSized(inner, uint64(len(inner)))
}

// wrapEBMLSized wraps a body in an EBML master declaring the given size. A
// declared size larger than the actual body models a truncated stream.
func wrapEBMLSized(inner []byte, declared uint64) []byte {
	var b bytes.Buffer
	b.Write([]byte{0x1A, 0x45, 0xDF, 0xA3})
	b.Write(encodeDataSize(declared, 0))
	b.Write(inner)
	return b.Bytes()
}

// buildUnknownMaster builds: EBMLVersion(known), unknown-ext(unknown),
// EBMLDocType(known) inside an EBML master. The unknown element uses an ID not
// present in the element table (0x81) and a non-minimal data-size encoding
// (4-byte VINT) to prove the encoding is preserved verbatim.
func buildUnknownMaster(t *testing.T) []byte {
	t.Helper()
	payload := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	inner := bytes.Buffer{}
	inner.Write([]byte{0x42, 0x86, 0x81, 0x07}) // EBMLVersion = 7
	inner.Write([]byte{0x81})                   // unknown extension ID
	inner.Write([]byte{0x10, 0x00, 0x00, 0x04}) // non-minimal 4-byte size VINT
	inner.Write(payload)
	inner.Write([]byte{0x42, 0x82, 0x84, 'w', 'e', 'b', 'm'}) // EBMLDocType
	return wrapEBML(inner.Bytes())
}

func TestUnknownElement_LosslessRoundtrip(t *testing.T) {
	raw := buildUnknownMaster(t)

	runForEachReader(t, raw, func(t *testing.T, r func() io.Reader) {
		var w unknownWrapper
		if err := Unmarshal(r(), &w); err != nil {
			t.Fatalf("Unexpected error: '%v'", err)
		}
		m := w.Header

		if m.A != 7 {
			t.Errorf("Known field A: expected 7, got %d", m.A)
		}
		if m.B != "webm" {
			t.Errorf("Known field B: expected 'webm', got %q", m.B)
		}
		if len(m.Unknown) != 1 {
			t.Fatalf("Expected 1 captured unknown element, got %d", len(m.Unknown))
		}
		ue := m.Unknown[0]
		if !bytes.Equal(ue.ID, []byte{0x81}) {
			t.Errorf("Unknown ID: expected [0x81], got %x", ue.ID)
		}
		if !bytes.Equal(ue.SizeHeader, []byte{0x10, 0x00, 0x00, 0x04}) {
			t.Errorf("Unknown size header not preserved: got %x", ue.SizeHeader)
		}
		if !bytes.Equal(ue.Payload, []byte{0xDE, 0xAD, 0xBE, 0xEF}) {
			t.Errorf("Unknown payload not preserved: got %x", ue.Payload)
		}

		// Marshal back; the bytes must be identical to the input.
		var out bytes.Buffer
		if err := Marshal(&w, &out); err != nil {
			t.Fatalf("Failed to Marshal: '%v'", err)
		}
		if !bytes.Equal(out.Bytes(), raw) {
			t.Errorf("Roundtrip differs from input:\nexpected: %x\ngot:      %x", raw, out.Bytes())
		}
	})
}

func TestUnknownElement_PreservesOrdering(t *testing.T) {
	// Two unknown elements: one before both known fields, one between them.
	inner := bytes.Buffer{}
	inner.Write([]byte{0x82, 0x81, 0x11})       // unknown 0x82 before A
	inner.Write([]byte{0x42, 0x86, 0x81, 0x01}) // A = 1
	inner.Write([]byte{0x84, 0x82, 0x22, 0x33}) // unknown 0x84 between A and B
	inner.Write([]byte{0x42, 0x82, 0x81, 'x'})  // B = "x"
	raw := wrapEBML(inner.Bytes())

	var w unknownWrapper
	if err := Unmarshal(bytes.NewReader(raw), &w); err != nil {
		t.Fatalf("Unexpected error: '%v'", err)
	}
	m := w.Header
	if len(m.Unknown) != 2 {
		t.Fatalf("Expected 2 unknown elements, got %d", len(m.Unknown))
	}
	// First unknown precedes field index 0 (A); second precedes field index 2 (B).
	if m.Unknown[0].beforeField != 0 {
		t.Errorf("First unknown anchor: expected 0, got %d", m.Unknown[0].beforeField)
	}
	if m.Unknown[1].beforeField != 2 {
		t.Errorf("Second unknown anchor: expected 2, got %d", m.Unknown[1].beforeField)
	}

	var out bytes.Buffer
	if err := Marshal(&w, &out); err != nil {
		t.Fatalf("Failed to Marshal: '%v'", err)
	}
	if !bytes.Equal(out.Bytes(), raw) {
		t.Errorf("Ordering not preserved:\nexpected: %x\ngot:      %x", raw, out.Bytes())
	}
}

func TestUnknownElement_TrailingUnknown(t *testing.T) {
	// An unknown element after the last known sibling must be anchored at the
	// Master end and survive a round-trip.
	inner := bytes.Buffer{}
	inner.Write([]byte{0x42, 0x86, 0x81, 0x03}) // A = 3
	inner.Write([]byte{0x42, 0x82, 0x81, 'z'})  // B = "z"
	inner.Write([]byte{0x87, 0x82, 0xCA, 0xFE}) // trailing unknown
	raw := wrapEBML(inner.Bytes())

	var w unknownWrapper
	if err := Unmarshal(bytes.NewReader(raw), &w); err != nil {
		t.Fatalf("Unexpected error: '%v'", err)
	}
	if len(w.Header.Unknown) != 1 {
		t.Fatalf("Expected 1 trailing unknown, got %d", len(w.Header.Unknown))
	}
	if w.Header.Unknown[0].beforeField != 3 {
		t.Errorf("Trailing unknown anchor: expected 3, got %d", w.Header.Unknown[0].beforeField)
	}

	var out bytes.Buffer
	if err := Marshal(&w, &out); err != nil {
		t.Fatalf("Failed to Marshal: '%v'", err)
	}
	if !bytes.Equal(out.Bytes(), raw) {
		t.Errorf("Trailing unknown not preserved:\nexpected: %x\ngot:      %x", raw, out.Bytes())
	}
}

func TestUnknownElement_ModifyKnownField(t *testing.T) {
	raw := buildUnknownMaster(t)

	var w unknownWrapper
	if err := Unmarshal(bytes.NewReader(raw), &w); err != nil {
		t.Fatalf("Unexpected error: '%v'", err)
	}
	// Modify known fields; the unknown extension must survive untouched.
	w.Header.A = 99
	w.Header.B = "matroska"

	var out bytes.Buffer
	if err := Marshal(&w, &out); err != nil {
		t.Fatalf("Failed to Marshal: '%v'", err)
	}

	var w2 unknownWrapper
	if err := Unmarshal(bytes.NewReader(out.Bytes()), &w2); err != nil {
		t.Fatalf("Re-Unmarshal failed: '%v'", err)
	}
	if w2.Header.A != 99 || w2.Header.B != "matroska" {
		t.Errorf("Known modification lost: %+v", w2.Header)
	}
	if len(w2.Header.Unknown) != 1 ||
		!bytes.Equal(w2.Header.Unknown[0].ID, []byte{0x81}) ||
		!bytes.Equal(w2.Header.Unknown[0].SizeHeader, []byte{0x10, 0x00, 0x00, 0x04}) ||
		!bytes.Equal(w2.Header.Unknown[0].Payload, []byte{0xDE, 0xAD, 0xBE, 0xEF}) {
		t.Errorf("Unknown element corrupted after modifying known fields: %+v", w2.Header.Unknown)
	}
}

func TestUnknownElement_NestedMaster(t *testing.T) {
	// An outer EBML master containing an unknown element, and a nested Info
	// master containing an unknown element between known children.
	nestedInner := bytes.Buffer{}
	nestedInner.Write([]byte{0x2A, 0xD7, 0xB1, 0x83, 0x0F, 0x42, 0x40}) // TimestampScale
	nestedInner.Write([]byte{0x84, 0x82, 0xAA, 0xBB})                   // unknown inside Info
	nestedInner.Write([]byte{0x4D, 0x80, 0x83, 'f', 'o', 'o'})          // MuxingApp

	type info struct {
		TimestampScale uint64           `ebml:"TimestampScale"`
		Unknown        []UnknownElement `ebml:",unknown"`
		MuxingApp      string           `ebml:"MuxingApp"`
	}
	type hdr struct {
		Version uint64           `ebml:"EBMLVersion"`
		Unknown []UnknownElement `ebml:",unknown"`
	}
	type outer struct {
		Header hdr  `ebml:"EBML"`
		Info   info `ebml:"Info"`
	}

	hdrBody := bytes.Buffer{}
	hdrBody.Write([]byte{0x42, 0x86, 0x81, 0x01})
	hdrBody.Write([]byte{0x81, 0x81, 0xCC}) // unknown inside EBML
	inner := bytes.Buffer{}
	inner.Write(wrapEBML(hdrBody.Bytes()))
	inner.Write([]byte{0x15, 0x49, 0xA9, 0x66})
	inner.Write(encodeDataSize(uint64(nestedInner.Len()), 0))
	inner.Write(nestedInner.Bytes())

	raw := inner.Bytes()
	var o outer
	if err := Unmarshal(bytes.NewReader(raw), &o); err != nil {
		t.Fatalf("Unexpected error: '%v'", err)
	}
	if len(o.Header.Unknown) != 1 || !bytes.Equal(o.Header.Unknown[0].Payload, []byte{0xCC}) {
		t.Errorf("Outer unknown not captured: %+v", o.Header.Unknown)
	}
	if len(o.Info.Unknown) != 1 || !bytes.Equal(o.Info.Unknown[0].Payload, []byte{0xAA, 0xBB}) {
		t.Errorf("Nested unknown not captured: %+v", o.Info.Unknown)
	}

	var out bytes.Buffer
	if err := Marshal(&o, &out); err != nil {
		t.Fatalf("Failed to Marshal: '%v'", err)
	}
	if !bytes.Equal(out.Bytes(), raw) {
		t.Errorf("Nested roundtrip differs:\nexpected: %x\ngot:      %x", raw, out.Bytes())
	}
}

func TestUnknownElement_Errors(t *testing.T) {
	type holder struct {
		A       uint64           `ebml:"EBMLVersion"`
		Unknown []UnknownElement `ebml:",unknown"`
	}
	type wrapper struct {
		Header holder `ebml:"EBML"`
	}

	t.Run("IndefiniteSizeUnknown", func(t *testing.T) {
		// Unknown 0x81 with unknown (indefinite) size is rejected because it
		// cannot be preserved inside a fixed-length Master.
		raw := wrapEBML([]byte{
			0x42, 0x86, 0x81, 0x01,
			0x81, 0xFF,
		})
		var w wrapper
		err := Unmarshal(bytes.NewReader(raw), &w)
		if !errs.Is(err, ErrIndefiniteUnknownElement) {
			t.Errorf("Expected error: '%v', got: '%v'", ErrIndefiniteUnknownElement, err)
		}
	})

	t.Run("SizeExceedsParentBoundary", func(t *testing.T) {
		// Unknown 0x81 declares 10 payload bytes but the Master ends sooner.
		// It must be rejected rather than swallowing following siblings.
		raw := wrapEBML([]byte{
			0x42, 0x86, 0x81, 0x01, // known A=1 (4 bytes)
			0x81, 0x8A, 0x00, 0x00, 0x00, // unknown claims 10 bytes; only 3 follow
		})
		var w wrapper
		err := Unmarshal(bytes.NewReader(raw), &w)
		if !errs.Is(err, ErrInvalidElementSize) {
			t.Errorf("Expected error: '%v', got: '%v'", ErrInvalidElementSize, err)
		}
	})

	t.Run("TruncatedPayload", func(t *testing.T) {
		// The unknown element's declared size fits the Master, but the stream
		// ends before the full payload is available. The Master declares a
		// size larger than the supplied bytes to model truncation, so the
		// boundary check passes and the payload read must fail explicitly.
		body := []byte{
			0x42, 0x86, 0x81, 0x01,
			0x81, 0x85, 0xAA, 0xBB, // 5 bytes declared, 2 present
		}
		raw := wrapEBMLSized(body, uint64(len(body))+16)
		var w wrapper
		err := Unmarshal(bytes.NewReader(raw), &w)
		if !errs.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("Expected error: '%v', got: '%v'", io.ErrUnexpectedEOF, err)
		}
	})

	t.Run("TruncatedSizeHeader", func(t *testing.T) {
		// A 4-byte size VINT is started but not completed.
		raw := wrapEBML([]byte{
			0x42, 0x86, 0x81, 0x01,
			0x81, 0x10, 0x00,
		})
		var w wrapper
		err := Unmarshal(bytes.NewReader(raw), &w)
		if !errs.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("Expected error: '%v', got: '%v'", io.ErrUnexpectedEOF, err)
		}
	})

	t.Run("DoesNotSwallowKnownSibling", func(t *testing.T) {
		// Even though the corrupt unknown claims a huge size, the following
		// known EBMLDocType must never be consumed as its payload.
		raw := wrapEBML([]byte{
			0x42, 0x86, 0x81, 0x01,
			0x81, 0x8F, 0x01, 0x02, 0x03, // claims 15 bytes
			0x42, 0x82, 0x81, 'x', // valid sibling inside the same Master
		})
		var w wrapper
		err := Unmarshal(bytes.NewReader(raw), &w)
		if !errs.Is(err, ErrInvalidElementSize) {
			t.Errorf("Expected error: '%v', got: '%v'", ErrInvalidElementSize, err)
		}
	})
}

func TestUnknownElement_DefaultModesUnchanged(t *testing.T) {
	raw := buildUnknownMaster(t)

	t.Run("StrictRejectsUnknown", func(t *testing.T) {
		// Struct without the holder keeps strict semantics.
		type strict struct {
			A uint64 `ebml:"EBMLVersion"`
			B string `ebml:"EBMLDocType"`
		}
		type strictWrapper struct {
			Header strict `ebml:"EBML"`
		}
		var s strictWrapper
		err := Unmarshal(bytes.NewReader(raw), &s)
		if !errs.Is(err, ErrUnknownElement) {
			t.Errorf("Expected error: '%v', got: '%v'", ErrUnknownElement, err)
		}
	})

	t.Run("IgnoreUnknownDropsIt", func(t *testing.T) {
		type ign struct {
			A uint64 `ebml:"EBMLVersion"`
			B string `ebml:"EBMLDocType"`
		}
		type ignWrapper struct {
			Header ign `ebml:"EBML"`
		}
		var s ignWrapper
		if err := Unmarshal(bytes.NewReader(raw), &s, WithIgnoreUnknown(true)); err != nil {
			t.Fatalf("Unexpected error: '%v'", err)
		}
		if s.Header.A != 7 || s.Header.B != "webm" {
			t.Errorf("Known fields mismatch after ignore: %+v", s.Header)
		}
	})
}

func TestUnknownElement_WrongHolderType(t *testing.T) {
	type bad struct {
		A       uint64 `ebml:"EBMLVersion"`
		Unknown []byte `ebml:",unknown"`
	}
	type badWrapper struct {
		Header bad `ebml:"EBML"`
	}
	raw := buildUnknownMaster(t)
	var b badWrapper
	err := Unmarshal(bytes.NewReader(raw), &b)
	if !errs.Is(err, ErrIncompatibleType) {
		t.Errorf("Unmarshal expected error: '%v', got: '%v'", ErrIncompatibleType, err)
	}

	var out bytes.Buffer
	if err := Marshal(&b, &out); !errs.Is(err, ErrIncompatibleType) {
		t.Errorf("Marshal expected error: '%v', got: '%v'", ErrIncompatibleType, err)
	}
}

func TestUnknownElement_TotalSize(t *testing.T) {
	ue := UnknownElement{
		ID:         []byte{0x81},
		SizeHeader: []byte{0x82},
		Payload:    []byte{0xAA, 0xBB},
	}
	if got, want := ue.TotalSize(), uint64(4); got != want {
		t.Errorf("TotalSize: expected %d, got %d", want, got)
	}
	// Sanity check the helper used to render error messages.
	if got := decodeVIntValue([]byte{0x10, 0x00, 0x00, 0x04}); got != 4 {
		t.Errorf("decodeVIntValue: expected 4, got %d", got)
	}
}
