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

// UnknownElement stores a raw EBML element whose Element ID is not known to
// the decoder, enabling lossless round-trip of Matroska extension elements.
//
// The original on-wire representation is kept verbatim: ID (including its
// multi-byte encoding), SizeHeader (the raw data-size VINT, including its
// width encoding) and Payload are concatenated back in that order on
// marshalling, so re-encoding reproduces the exact original bytes.
//
// UnknownElement values are captured only by a struct field of type
// []UnknownElement tagged `ebml:",unknown"` inside a Master element.
// Relative ordering against the known sibling elements is preserved through
// the unexported anchor; callers must not construct values that rely on a
// particular anchor.
type UnknownElement struct {
	// ID is the raw Element ID including its VINT length marker bits.
	ID []byte
	// SizeHeader is the raw data-size VINT, including length marker bits.
	SizeHeader []byte
	// Payload is the raw element content of DataSize bytes.
	Payload []byte

	// beforeField is the struct field index of the next known sibling.
	// Unknown elements after the last known sibling (or with no following
	// sibling) use the field count, which flushes them at the Master end.
	beforeField int
}

// TotalSize returns the total on-wire size of the element: Element ID,
// data-size VINT and payload.
func (e UnknownElement) TotalSize() uint64 {
	return uint64(len(e.ID) + len(e.SizeHeader) + len(e.Payload))
}
