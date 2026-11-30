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

package ebml_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"testing"

	"github.com/at-wat/ebml-go"
)

// attachedFile mirrors the Matroska AttachedFile element layout for marshalling.
type attachedFile struct {
	Description string `ebml:"FileDescription,omitempty"`
	Name        string `ebml:"FileName"`
	MimeType    string `ebml:"FileMimeType"`
	Data        []byte `ebml:"FileData"`
	UID         uint64 `ebml:"FileUID"`
}

type attachmentsElement struct {
	AttachedFile []attachedFile `ebml:"AttachedFile"`
}

type attachmentSegment struct {
	Attachments attachmentsElement `ebml:"Attachments"`
}

type attachmentDoc struct {
	Header struct {
		EBMLVersion        uint64 `ebml:"EBMLVersion"`
		EBMLReadVersion    uint64 `ebml:"EBMLReadVersion"`
		EBMLMaxIDLength    uint64 `ebml:"EBMLMaxIDLength"`
		EBMLMaxSizeLength  uint64 `ebml:"EBMLMaxSizeLength"`
		DocType            string `ebml:"EBMLDocType"`
		DocTypeVersion     uint64 `ebml:"EBMLDocTypeVersion"`
		DocTypeReadVersion uint64 `ebml:"EBMLDocTypeReadVersion"`
	} `ebml:"EBML"`
	Segment attachmentSegment `ebml:"Segment"`
}

func marshalAttachmentDoc(t *testing.T, files []attachedFile) []byte {
	t.Helper()
	doc := attachmentDoc{
		Segment: attachmentSegment{
			Attachments: attachmentsElement{AttachedFile: files},
		},
	}
	doc.Header.EBMLVersion = 1
	doc.Header.EBMLReadVersion = 1
	doc.Header.EBMLMaxIDLength = 4
	doc.Header.EBMLMaxSizeLength = 8
	doc.Header.DocType = "matroska"
	doc.Header.DocTypeVersion = 4
	doc.Header.DocTypeReadVersion = 2

	var buf bytes.Buffer
	if err := ebml.Marshal(&doc, &buf); err != nil {
		t.Fatalf("Failed to marshal test document: '%v'", err)
	}
	return buf.Bytes()
}

// countingReadSeeker wraps a ReadSeeker and counts the payload bytes read
// through Read so tests can prove that listing does not load attachment data.
type countingReadSeeker struct {
	io.ReadSeeker
	readBytes int64
}

func (r *countingReadSeeker) Read(b []byte) (int, error) {
	n, err := r.ReadSeeker.Read(b)
	r.readBytes += int64(n)
	return n, err
}

// coverPNG and fontTTF are fixed, distinctive payloads with byte boundaries a
// mutation could accidentally cross. Neither starts or ends with zero so
// truncation or extra padding is detectable.
var coverPNG = bytes.Repeat([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, 128) // 1024 bytes
var fontTTF = append([]byte{0x00, 0x01, 0x00, 0x00}, bytes.Repeat([]byte{0x7F, 0xE2, 0x13, 0x44}, 255)...)

func fixedSampleFiles() []attachedFile {
	// Copy because callers may mutate the payloads.
	cover := append([]byte(nil), coverPNG...)
	font := append([]byte(nil), fontTTF...)
	return []attachedFile{
		{
			Description: "cover",
			Name:        "cover.png",
			MimeType:    "image/png",
			Data:        cover,
			UID:         1,
		},
		{
			Description: "subtitle font",
			Name:        "subfont.ttf",
			MimeType:    "application/x-font-ttf",
			Data:        font,
			UID:         2,
		},
	}
}

func TestListAttachments_FixedSample(t *testing.T) {
	bin := marshalAttachmentDoc(t, fixedSampleFiles())
	files := fixedSampleFiles()

	cr := &countingReadSeeker{ReadSeeker: bytes.NewReader(bin)}
	got, err := ebml.ListAttachments(cr)
	if err != nil {
		t.Fatalf("ListAttachments returned error: '%v'", err)
	}

	want := []ebml.Attachment{
		{FileName: "cover.png", MimeType: "image/png", UID: 1, Size: uint64(len(files[0].Data))},
		{FileName: "subfont.ttf", MimeType: "application/x-font-ttf", UID: 2, Size: uint64(len(files[1].Data))},
	}
	if len(got) != len(want) {
		t.Fatalf("Number of attachments: want %d, got %d", len(want), len(got))
	}
	for i := range want {
		if got[i].FileName != want[i].FileName ||
			got[i].MimeType != want[i].MimeType ||
			got[i].UID != want[i].UID ||
			got[i].Size != want[i].Size {
			t.Errorf("Attachment[%d]: want %+v, got %+v", i, want[i], got[i])
		}
	}

	// Listing must not pull any attachment payload bytes through Read: every
	// payload byte is skipped with Seek, so the total read is bounded by the
	// document size minus both payloads.
	if maxRead := int64(len(bin)) - int64(len(coverPNG)) - int64(len(fontTTF)); cr.readBytes > maxRead {
		t.Errorf("Listing read %d bytes (limit %d); payloads must be seeked over not read",
			cr.readBytes, maxRead)
	}

	// The seek position must be restored to where the caller started.
	pos, err := cr.Seek(0, io.SeekCurrent)
	if err != nil {
		t.Fatalf("Seek: '%v'", err)
	}
	if pos != 0 {
		t.Errorf("Stream position after ListAttachments: want 0, got %d", pos)
	}
}

func TestOpenAttachment_FixedSampleByteBoundaries(t *testing.T) {
	files := fixedSampleFiles()
	bin := marshalAttachmentDoc(t, files)

	for i, want := range files {
		r, meta, err := ebml.OpenAttachment(bytes.NewReader(bin), want.UID)
		if err != nil {
			t.Fatalf("OpenAttachment(%d): '%v'", want.UID, err)
		}
		if meta.FileName != want.Name || meta.MimeType != want.MimeType ||
			meta.UID != want.UID || meta.Size != uint64(len(want.Data)) {
			t.Errorf("Metadata mismatch: want %+v, got %+v", want, meta)
		}

		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("ReadAll attachment %d: '%v'", want.UID, err)
		}
		if !bytes.Equal(got, want.Data) {
			t.Errorf("Attachment %d payload mismatch (len want %d got %d)",
				want.UID, len(want.Data), len(got))
		}
		// The limited reader must stop exactly at the payload boundary.
		var extra [1]byte
		if n, err := r.Read(extra[:]); err != io.EOF || n != 0 {
			t.Errorf("Attachment %d: want EOF at boundary, got n=%d err=%v", i, n, err)
		}
	}
}

func TestOpenAttachment_CallerControlsReadAmount(t *testing.T) {
	files := fixedSampleFiles()
	bin := marshalAttachmentDoc(t, files)

	r, meta, err := ebml.OpenAttachment(bytes.NewReader(bin), 1)
	if err != nil {
		t.Fatalf("OpenAttachment: '%v'", err)
	}

	chunk := make([]byte, 100)
	var collected []byte
	for total := uint64(0); total < meta.Size; total += 100 {
		n, err := r.Read(chunk)
		if err != nil && err != io.EOF {
			t.Fatalf("Read: '%v'", err)
		}
		collected = append(collected, chunk[:n]...)
		if err == io.EOF {
			break
		}
	}
	if !bytes.Equal(collected, files[0].Data) {
		t.Errorf("Chunked read assembled %d bytes, want %d", len(collected), len(files[0].Data))
	}
}

func TestAttachment_Open(t *testing.T) {
	bin := marshalAttachmentDoc(t, fixedSampleFiles())

	got, err := ebml.ListAttachments(bytes.NewReader(bin))
	if err != nil {
		t.Fatalf("ListAttachments: '%v'", err)
	}
	r, err := got[1].Open()
	if err != nil {
		t.Fatalf("Attachment.Open: '%v'", err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: '%v'", err)
	}
	if !bytes.Equal(data, fontTTF) {
		t.Errorf("Payload mismatch (len %d want %d)", len(data), len(fontTTF))
	}

	// Re-opening seeks back to the start of the payload.
	r2, err := got[1].Open()
	if err != nil {
		t.Fatalf("Second Attachment.Open: '%v'", err)
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(r2, head); err != nil {
		t.Fatalf("ReadFull: '%v'", err)
	}
	if !bytes.Equal(head, fontTTF[:4]) {
		t.Errorf("Re-open did not seek back to payload start: % x", head)
	}
}

func TestListAttachments_EmptyDocument(t *testing.T) {
	// A valid EBML document without any Segment/Attachments.
	doc := struct {
		Header struct {
			DocType string `ebml:"EBMLDocType"`
		} `ebml:"EBML"`
	}{}
	doc.Header.DocType = "matroska"
	var buf bytes.Buffer
	if err := ebml.Marshal(&doc, &buf); err != nil {
		t.Fatalf("Marshal: '%v'", err)
	}
	got, err := ebml.ListAttachments(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ListAttachments: '%v'", err)
	}
	if len(got) != 0 {
		t.Errorf("Want no attachments, got %d", len(got))
	}
}

func TestOpenAttachment_UnknownUID(t *testing.T) {
	bin := marshalAttachmentDoc(t, fixedSampleFiles())
	r, meta, err := ebml.OpenAttachment(bytes.NewReader(bin), 9999)
	if !errors.Is(err, ebml.ErrAttachmentNotFound) {
		t.Fatalf("Want ErrAttachmentNotFound, got r=%v meta=%v err=%v", r, meta, err)
	}
}

func TestOpenAttachment_DuplicateUID(t *testing.T) {
	files := fixedSampleFiles()
	files[1].UID = files[0].UID // duplicate FileUID
	bin := marshalAttachmentDoc(t, files)

	// Listing preserves both attachments, including the duplicate.
	got, err := ebml.ListAttachments(bytes.NewReader(bin))
	if err != nil {
		t.Fatalf("ListAttachments: '%v'", err)
	}
	if len(got) != 2 || got[0].UID != 1 || got[1].UID != 1 {
		t.Fatalf("Want both duplicate attachments listed, got %+v", got)
	}

	_, _, err = ebml.OpenAttachment(bytes.NewReader(bin), 1)
	if !errors.Is(err, ebml.ErrDuplicateAttachment) {
		t.Fatalf("Want ErrDuplicateAttachment, got '%v'", err)
	}
}

func TestListAttachments_ZeroUID(t *testing.T) {
	files := fixedSampleFiles()
	files[0].UID = 0
	bin := marshalAttachmentDoc(t, files)

	got, err := ebml.ListAttachments(bytes.NewReader(bin))
	if err != nil {
		t.Fatalf("ListAttachments: '%v'", err)
	}
	if len(got) != 2 {
		t.Fatalf("Want 2 attachments, got %d", len(got))
	}
	if got[0].UID != 0 {
		t.Errorf("Zero UID not preserved: got %d", got[0].UID)
	}

	r, _, err := ebml.OpenAttachment(bytes.NewReader(bin), 0)
	if err != nil {
		t.Fatalf("OpenAttachment(0): '%v'", err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: '%v'", err)
	}
	if !bytes.Equal(data, files[0].Data) {
		t.Errorf("Zero-UID payload mismatch")
	}
}

func TestListAttachments_MissingRequiredFields(t *testing.T) {
	full := attachedFile{
		Name:     "cover.png",
		MimeType: "image/png",
		Data:     []byte{1, 2, 3, 4},
		UID:      7,
	}
	cases := map[string]func(*attachedFile){
		"MissingFileUID":      func(f *attachedFile) { f.UID = 0 },
		"MissingFileData":     func(f *attachedFile) { f.Data = nil },
		"MissingFileName":     func(f *attachedFile) { f.Name = "" },
		"MissingFileMimeType": func(f *attachedFile) { f.MimeType = "" },
	}
	// Struct tags cannot drop fields conditionally, so craft each case manually.
	rawChild := map[string][]byte{}
	for name, mutate := range cases {
		f := full
		mutate(&f)

		type partialFile struct {
			Name     string `ebml:"FileName,omitempty"`
			MimeType string `ebml:"FileMimeType,omitempty"`
			Data     []byte `ebml:"FileData,omitempty"`
			UID      uint64 `ebml:"FileUID,omitempty"`
		}
		pf := partialFile{Name: f.Name, MimeType: f.MimeType, Data: f.Data, UID: f.UID}
		doc := struct {
			Segment struct {
				Attachments struct {
					AttachedFile []partialFile `ebml:"AttachedFile"`
				} `ebml:"Attachments"`
			} `ebml:"Segment"`
		}{}
		doc.Segment.Attachments.AttachedFile = []partialFile{pf}
		var buf bytes.Buffer
		if err := ebml.Marshal(&doc, &buf); err != nil {
			t.Fatalf("%s: Marshal: '%v'", name, err)
		}
		rawChild[name] = buf.Bytes()
	}

	for name, bin := range rawChild {
		_, err := ebml.ListAttachments(bytes.NewReader(bin))
		if !errors.Is(err, ebml.ErrMissingRequiredField) {
			t.Errorf("%s: want ErrMissingRequiredField, got '%v'", name, err)
		}
	}
}

// findElement returns the offset of the first occurrence of the given EBML
// element ID bytes in b.
func findElement(t *testing.T, b, id []byte) int {
	t.Helper()
	idx := bytes.Index(b, id)
	if idx < 0 {
		t.Fatalf("element ID % x not found", id)
	}
	return idx
}

func TestListAttachments_CorruptLength(t *testing.T) {
	bin := marshalAttachmentDoc(t, fixedSampleFiles())

	// Element IDs used to locate the element to corrupt.
	fileDataID := []byte{0x46, 0x5C}
	idOff := findElement(t, bin, fileDataID)

	t.Run("SizeLargerThanParent", func(t *testing.T) {
		corrupt := append([]byte(nil), bin...)
		// FileData size is encoded right after its 2-byte ID. Replace the
		// original size VINT with a valid 2-byte VINT encoding 512
		// (0x42 0x00), which is larger than the AttachedFile/Segment boundary.
		corrupt[idOff+2] = 0x42
		corrupt[idOff+3] = 0x00
		_, err := ebml.ListAttachments(bytes.NewReader(corrupt))
		if !errors.Is(err, ebml.ErrInvalidElementSize) {
			t.Fatalf("Want ErrInvalidElementSize, got '%v'", err)
		}
	})

	t.Run("TruncatedDataSizeHeader", func(t *testing.T) {
		// Cut the stream in the middle of the FileData size VINT.
		corrupt := append([]byte(nil), bin[:idOff+3]...)
		_, err := ebml.ListAttachments(bytes.NewReader(corrupt))
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("Want io.ErrUnexpectedEOF, got '%v'", err)
		}
	})
}

func TestListAttachments_ShortRead(t *testing.T) {
	bin := marshalAttachmentDoc(t, fixedSampleFiles())

	t.Run("TruncatedPayload", func(t *testing.T) {
		fileDataID := []byte{0x46, 0x5C}
		idOff := findElement(t, bin, fileDataID)
		// Keep the full header (ID + size) but drop part of the declared payload.
		corrupt := append([]byte(nil), bin[:idOff+4]...)
		corrupt = append(corrupt, bin[idOff+4:idOff+20]...)
		_, err := ebml.ListAttachments(bytes.NewReader(corrupt))
		if err == nil {
			t.Fatal("Want error on truncated FileData payload, got nil")
		}
	})

	t.Run("TruncatedElementID", func(t *testing.T) {
		attachedFileID := []byte{0x61, 0xA7}
		idOff := findElement(t, bin, attachedFileID)
		corrupt := append([]byte(nil), bin[:idOff+1]...)
		_, err := ebml.ListAttachments(bytes.NewReader(corrupt))
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("Want io.ErrUnexpectedEOF, got '%v'", err)
		}
	})

	t.Run("ShortReadOnOpen", func(t *testing.T) {
		fileDataID := []byte{0x46, 0x5C}
		idOff := findElement(t, bin, fileDataID)
		// Declare the full payload length but truncate the actual bytes.
		corrupt := append([]byte(nil), bin[:idOff+4]...)
		corrupt = append(corrupt, bin[idOff+4:idOff+4+50]...)
		r, meta, err := ebml.OpenAttachment(bytes.NewReader(corrupt), 1)
		if err != nil {
			// Listing itself may fail first because the parent boundary check
			// detects the truncation; either outcome is acceptable.
			return
		}
		buf := make([]byte, meta.Size)
		if _, err := io.ReadFull(r, buf); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("Want io.ErrUnexpectedEOF reading short payload, got '%v'", err)
		}
	})
}

func TestListAttachments_UnknownElementID(t *testing.T) {
	bin := marshalAttachmentDoc(t, fixedSampleFiles())
	// 0x81 is deliberately not part of the Matroska element table.
	unknown := []byte{0x81, 0x81, 0x01}
	corrupt := append([]byte(nil), bin...)
	corrupt = append(corrupt, unknown...)
	_, err := ebml.ListAttachments(bytes.NewReader(corrupt))
	if !errors.Is(err, ebml.ErrUnknownElement) {
		t.Fatalf("Want ErrUnknownElement, got '%v'", err)
	}
}

func TestListAttachments_DoesNotAffectBlockReading(t *testing.T) {
	// Build a document carrying a real media Cluster/SimpleBlock plus the
	// attachments, then prove both APIs work against the same bytes.
	type testCluster struct {
		Timecode    uint64       `ebml:"Timecode"`
		SimpleBlock []ebml.Block `ebml:"SimpleBlock"`
	}
	type testTracks struct {
		TrackEntry []map[string]interface{} `ebml:"TrackEntry"`
	}
	type testSegment struct {
		Tracks      testTracks         `ebml:"Tracks"`
		Attachments attachmentsElement `ebml:"Attachments"`
		Cluster     []testCluster      `ebml:"Cluster,size=unknown"`
	}
	doc := struct {
		Header struct {
			DocType string `ebml:"EBMLDocType"`
		} `ebml:"EBML"`
		Segment testSegment `ebml:"Segment,size=unknown"`
	}{}
	doc.Header.DocType = "webm"
	doc.Segment.Tracks.TrackEntry = []map[string]interface{}{
		{"TrackNumber": uint(1)},
	}
	doc.Segment.Attachments.AttachedFile = fixedSampleFiles()
	frame := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	doc.Segment.Cluster = []testCluster{
		{
			Timecode: 42,
			SimpleBlock: []ebml.Block{
				{TrackNumber: 1, Timecode: 0, Keyframe: true, Data: [][]byte{frame}},
			},
		},
	}
	var buf bytes.Buffer
	if err := ebml.Marshal(&doc, &buf); err != nil {
		t.Fatalf("Marshal: '%v'", err)
	}
	bin := buf.Bytes()

	// 1. Attachment listing and extraction on the shared document.
	att, err := ebml.ListAttachments(bytes.NewReader(bin))
	if err != nil {
		t.Fatalf("ListAttachments: '%v'", err)
	}
	if len(att) != 2 {
		t.Fatalf("Want 2 attachments, got %d", len(att))
	}
	r, _, err := ebml.OpenAttachment(bytes.NewReader(bin), 2)
	if err != nil {
		t.Fatalf("OpenAttachment: '%v'", err)
	}
	data, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(data, fontTTF) {
		t.Fatalf("Font payload mismatch: err=%v equal=%v", err, bytes.Equal(data, fontTTF))
	}

	// 2. The same bytes still unmarshal the media block through the generic API.
	var decoded struct {
		Segment struct {
			Cluster []testCluster `ebml:"Cluster,size=unknown"`
		} `ebml:"Segment,size=unknown"`
	}
	if err := ebml.Unmarshal(bytes.NewReader(bin), &decoded); err != nil {
		t.Fatalf("Unmarshal after attachment scan: '%v'", err)
	}
	if len(decoded.Segment.Cluster) != 1 {
		t.Fatalf("Want 1 cluster, got %d", len(decoded.Segment.Cluster))
	}
	gotBlock := decoded.Segment.Cluster[0].SimpleBlock
	if len(gotBlock) != 1 || !reflect.DeepEqual(gotBlock[0].Data[0], frame) {
		t.Errorf("Block data changed: got %+v", gotBlock)
	}
	if decoded.Segment.Cluster[0].Timecode != 42 {
		t.Errorf("Cluster timecode: want 42, got %d", decoded.Segment.Cluster[0].Timecode)
	}
}

func TestListAttachments_LargePayloadNotLoaded(t *testing.T) {
	// 4 MiB attachment: listing should only move the seek cursor, never
	// allocate or read the payload.
	big := make([]byte, 4<<20)
	for i := range big {
		big[i] = byte(i * 7)
	}
	files := []attachedFile{
		{Name: "big.dat", MimeType: "application/octet-stream", Data: big, UID: 55},
	}
	bin := marshalAttachmentDoc(t, files)

	cr := &countingReadSeeker{ReadSeeker: bytes.NewReader(bin)}
	got, err := ebml.ListAttachments(cr)
	if err != nil {
		t.Fatalf("ListAttachments: '%v'", err)
	}
	if got[0].Size != uint64(len(big)) {
		t.Fatalf("Size: want %d, got %d", len(big), got[0].Size)
	}
	if cr.readBytes > 256 {
		t.Errorf("Listing read %d bytes of a %d-byte payload; should seek instead",
			cr.readBytes, len(big))
	}
	// Extraction still yields the exact payload.
	r, _, err := ebml.OpenAttachment(bytes.NewReader(bin), 55)
	if err != nil {
		t.Fatalf("OpenAttachment: '%v'", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: '%v'", err)
	}
	if !bytes.Equal(out, big) {
		t.Errorf("Large payload round-trip mismatch")
	}
}

func TestListAttachments_OverflowingSize(t *testing.T) {
	bin := marshalAttachmentDoc(t, fixedSampleFiles())
	fileDataID := []byte{0x46, 0x5C}
	idOff := findElement(t, bin, fileDataID)

	corrupt := append([]byte(nil), bin...)
	// Replace the FileData size VINT with an 8-byte VINT (0x01 prefix) whose
	// payload size is math.MaxInt64, which overflows when the end offset is
	// computed. The original one/two-byte size header must be expanded in
	// place, so the document is rebuilt around the new header.
	newHeader := []byte{0x01, 0x7F, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	// Locate the original size VINT length from its marker bits.
	origSizeLen := ebmlVIntLength(corrupt[idOff+2])
	rebuilt := make([]byte, 0, len(corrupt)+len(newHeader)-origSizeLen)
	rebuilt = append(rebuilt, corrupt[:idOff+2]...)
	rebuilt = append(rebuilt, newHeader...)
	rebuilt = append(rebuilt, corrupt[idOff+2+origSizeLen:]...)

	_, err := ebml.ListAttachments(bytes.NewReader(rebuilt))
	if !errors.Is(err, ebml.ErrInvalidElementSize) {
		t.Fatalf("Want ErrInvalidElementSize, got '%v'", err)
	}
}

// ebmlVIntLength returns the encoded length of an EBML VINT from its first
// byte: the position of the highest set bit fixes the width (1..8).
func ebmlVIntLength(b byte) int {
	n := 1
	for mask := byte(0x40); b&mask == 0; mask >>= 1 {
		n++
	}
	return n
}

func TestListAttachments_UnknownSizeSegment(t *testing.T) {
	// Streaming layout: Segment and Attachments use unknown sizes. The scanner
	// must still find the files and terminate cleanly at EOF.
	type unknownDoc struct {
		Header struct {
			DocType string `ebml:"EBMLDocType"`
		} `ebml:"EBML"`
		Segment struct {
			Attachments attachmentsElement `ebml:"Attachments,size=unknown"`
		} `ebml:"Segment,size=unknown"`
	}
	doc := unknownDoc{}
	doc.Header.DocType = "matroska"
	doc.Segment.Attachments.AttachedFile = fixedSampleFiles()
	var buf bytes.Buffer
	if err := ebml.Marshal(&doc, &buf); err != nil {
		t.Fatalf("Marshal: '%v'", err)
	}

	got, err := ebml.ListAttachments(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ListAttachments on unknown-size masters: '%v'", err)
	}
	if len(got) != 2 {
		t.Fatalf("Want 2 attachments, got %d", len(got))
	}
	r, _, err := ebml.OpenAttachment(bytes.NewReader(buf.Bytes()), 2)
	if err != nil {
		t.Fatalf("OpenAttachment: '%v'", err)
	}
	data, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(data, fontTTF) {
		t.Fatalf("Payload mismatch: err=%v", err)
	}
}

func TestListAttachments_DeeplyNestedUnknownMasters(t *testing.T) {
	// Nest many unknown-size Cluster masters beyond the depth limit.
	var bin []byte
	{
		type nest struct {
			Cluster []nest `ebml:"Cluster,size=unknown"`
		}
		doc := struct {
			Segment nest `ebml:"Segment,size=unknown"`
		}{}
		cur := &doc.Segment
		for i := 0; i < 70; i++ {
			cur.Cluster = []nest{{}}
			cur = &cur.Cluster[0]
		}
		var buf bytes.Buffer
		if err := ebml.Marshal(&doc, &buf); err != nil {
			t.Fatalf("Marshal: '%v'", err)
		}
		bin = buf.Bytes()
	}
	_, err := ebml.ListAttachments(bytes.NewReader(bin))
	if !errors.Is(err, ebml.ErrInvalidElementSize) {
		t.Fatalf("Want ErrInvalidElementSize on excessive nesting, got '%v'", err)
	}
}

// noSeekReadSeeker satisfies io.ReadSeeker but fails every Seek, proving the
// addressable-input contract is enforced rather than silently downgrading to
// full reads.
type noSeekReadSeeker struct {
	r io.ReadSeeker
}

func (s *noSeekReadSeeker) Read(b []byte) (int, error) { return s.r.Read(b) }
func (s *noSeekReadSeeker) Seek(_ int64, _ int) (int64, error) {
	return 0, errors.New("seek not supported")
}

func TestListAttachments_SeekUnsupported(t *testing.T) {
	bin := marshalAttachmentDoc(t, fixedSampleFiles())
	// The addressable API relies on Seek to avoid loading payloads; a source
	// that cannot report its position must fail instead of reading everything.
	if _, err := ebml.ListAttachments(&noSeekReadSeeker{r: bytes.NewReader(bin)}); err == nil {
		t.Fatal("Want error when the source cannot seek")
	}
}

func TestListAttachments_ZeroSizeFileData(t *testing.T) {
	// A present but empty FileData is valid: Size 0, empty stream on Open.
	files := []attachedFile{
		{Name: "empty.txt", MimeType: "text/plain", Data: []byte{}, UID: 9},
	}
	bin := marshalAttachmentDoc(t, files)
	got, err := ebml.ListAttachments(bytes.NewReader(bin))
	if err != nil {
		t.Fatalf("ListAttachments: '%v'", err)
	}
	if len(got) != 1 || got[0].Size != 0 {
		t.Fatalf("Want one zero-size attachment, got %+v", got)
	}
	r, _, err := ebml.OpenAttachment(bytes.NewReader(bin), 9)
	if err != nil {
		t.Fatalf("OpenAttachment: '%v'", err)
	}
	data, err := io.ReadAll(r)
	if err != nil || len(data) != 0 {
		t.Fatalf("Want empty payload, got len=%d err=%v", len(data), err)
	}
}

func ExampleListAttachments() {
	doc := attachmentDoc{}
	doc.Header.DocType = "matroska"
	doc.Segment.Attachments.AttachedFile = []attachedFile{
		{
			Name:     "cover.png",
			MimeType: "image/png",
			Data:     []byte{0x89, 0x50, 0x4E, 0x47},
			UID:      1,
		},
	}
	var buf bytes.Buffer
	if err := ebml.Marshal(&doc, &buf); err != nil {
		panic(err)
	}

	// Listing reads only headers and scalar metadata; the image bytes are
	// skipped with Seek, never loaded into memory.
	attachments, err := ebml.ListAttachments(bytes.NewReader(buf.Bytes()))
	if err != nil {
		panic(err)
	}
	for _, a := range attachments {
		fmt.Printf("%s (%s) UID=%d size=%d\n", a.FileName, a.MimeType, a.UID, a.Size)
	}

	// Stream the raw payload of a specific attachment by UID.
	r, a, err := ebml.OpenAttachment(bytes.NewReader(buf.Bytes()), 1)
	if err != nil {
		panic(err)
	}
	payload, err := io.ReadAll(r)
	if err != nil {
		panic(err)
	}
	fmt.Printf("read %d/%d bytes: % x\n", len(payload), a.Size, payload)

	if _, _, err := ebml.OpenAttachment(bytes.NewReader(buf.Bytes()), 42); err != nil {
		fmt.Println(errors.Is(err, ebml.ErrAttachmentNotFound))
	}
	// Output:
	// cover.png (image/png) UID=1 size=4
	// read 4/4 bytes: 89 50 4e 47
	// true
}
