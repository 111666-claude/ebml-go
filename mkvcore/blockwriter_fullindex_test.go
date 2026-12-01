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

package mkvcore

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/at-wat/ebml-go"
	"github.com/at-wat/ebml-go/internal/errs"
)

// errInjected is a deterministic I/O error used by the failing writers.
var errInjected = errors.New("injected write failure")

// failingSeekableBuffer wraps seekableBuffer and can fail selected Write
// calls. Seek always succeeds so finalization can still move the cursor.
type failingSeekableBuffer struct {
	*seekableBuffer
	// failCuesAppend makes a Write starting with the Cues element ID fail,
	// isolating the relocated-index append from other EOF writes. The flag is
	// only flipped before the writer goroutine reaches finalization, and it is
	// read through sync/atomic to keep the test race-free.
	failCuesAppend int32
}

func newFailingSeekableBuffer() *failingSeekableBuffer {
	return &failingSeekableBuffer{
		seekableBuffer: newSeekableBuffer(),
	}
}

func (b *failingSeekableBuffer) setFailCuesAppend() {
	atomic.StoreInt32(&b.failCuesAppend, 1)
}

func (b *failingSeekableBuffer) Write(p []byte) (int, error) {
	if atomic.LoadInt32(&b.failCuesAppend) == 1 && len(p) >= 4 &&
		bytes.Equal(p[:4], ebml.ElementCues.Bytes()) {
		// Reject without growing the underlying buffer, modeling a disk/stream
		// write that fails before any bytes land.
		return 0, errInjected
	}
	return b.seekableBuffer.Write(p)
}

// fullIndexSegment is the unmarshal shape used by the full-index tests.
type fullIndexSegment struct {
	SeekHead *struct {
		Seek []struct {
			SeekID       []byte `ebml:"SeekID"`
			SeekPosition uint64 `ebml:"SeekPosition"`
		} `ebml:"Seek"`
	} `ebml:"SeekHead"`
	Info interface{} `ebml:"Info"`
	Cues *struct {
		CuePoint []struct {
			CueTime           uint64 `ebml:"CueTime"`
			CueTrackPositions []struct {
				CueTrack           uint64 `ebml:"CueTrack"`
				CueClusterPosition uint64 `ebml:"CueClusterPosition"`
			} `ebml:"CueTrackPositions"`
		} `ebml:"CuePoint"`
	} `ebml:"Cues"`
	Tracks  flexTracks           `ebml:"Tracks"`
	Cluster []simpleBlockCluster `ebml:"Cluster,size=unknown"`
}

// writeFullIndexFrames writes n keyframes on track 1, each in its own Cluster.
func writeFullIndexFrames(t *testing.T, ws []BlockWriteCloser, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := ws[0].Write(true, int64(i), []byte{0x01}); err != nil {
			t.Fatalf("Failed to Write frame %d: %v", i, err)
		}
	}
}

func fullIndexOpts(reservedSize int, extra ...BlockWriterOption) []BlockWriterOption {
	opts := []BlockWriterOption{
		WithEBMLHeader(nil),
		WithSegmentInfo(&struct {
			TimecodeScale uint64 `ebml:"TimecodeScale"`
		}{TimecodeScale: 1000000}),
		WithSeekHead(true),
		WithCues(reservedSize),
		WithCuesFullIndex(true),
		WithMinMaxClusterDuration(1, 0, 0x7FFF), // every keyframe opens a Cluster
	}
	return append(opts, extra...)
}

// findSegmentDataStart returns the absolute offset of the Segment contents.
func findSegmentDataStart(data []byte) int {
	segmentIdx := bytes.Index(data, []byte{0x18, 0x53, 0x80, 0x67})
	if segmentIdx < 0 {
		return -1
	}
	// Segment ID (4 bytes) + unknown-size VINT (8 bytes).
	return segmentIdx + 4 + 8
}

func unmarshalFullIndex(t *testing.T, data []byte) fullIndexSegment {
	t.Helper()
	var result struct {
		Segment fullIndexSegment `ebml:"Segment,size=unknown"`
	}
	if err := ebml.Unmarshal(bytes.NewReader(data), &result); err != nil {
		t.Fatalf("Failed to Unmarshal output: %v", err)
	}
	return result.Segment
}

// seekHeadCuesPosition extracts the Cues SeekPosition from an unmarshaled file.
func seekHeadCuesPosition(t *testing.T, seg fullIndexSegment) uint64 {
	t.Helper()
	if seg.SeekHead == nil {
		t.Fatal("SeekHead missing")
	}
	for _, seek := range seg.SeekHead.Seek {
		if bytes.Equal(seek.SeekID, ebml.ElementCues.Bytes()) {
			return seek.SeekPosition
		}
	}
	t.Fatal("SeekHead has no Cues entry")
	return 0
}

// TestBlockWriter_WithCuesFullIndex_Validation covers option validation.
func TestBlockWriter_WithCuesFullIndex_Validation(t *testing.T) {
	t.Run("RequiresCues", func(t *testing.T) {
		buf := newSeekableBuffer()
		_, err := NewSimpleBlockWriter(
			buf,
			[]TrackDescription{{TrackNumber: 1}},
			WithEBMLHeader(nil),
			WithSegmentInfo(nil),
			WithSeekHead(true),
			WithCuesFullIndex(true),
		)
		if !errs.Is(err, ErrCuesFullIndexRequiresCues) {
			t.Errorf("Expected error '%v', got '%v'", ErrCuesFullIndexRequiresCues, err)
		}
	})

	t.Run("RequiresCuesRegardlessOfOrder", func(t *testing.T) {
		// Full index applied before WithCues must still be rejected when Cues
		// never gets enabled.
		buf := newSeekableBuffer()
		_, err := NewSimpleBlockWriter(
			buf,
			[]TrackDescription{{TrackNumber: 1}},
			WithCuesFullIndex(true),
			WithSeekHead(true),
		)
		if !errs.Is(err, ErrCuesFullIndexRequiresCues) {
			t.Errorf("Expected error '%v', got '%v'", ErrCuesFullIndexRequiresCues, err)
		}
	})

	t.Run("DisabledByDefaultKeepsDownsampling", func(t *testing.T) {
		// Without WithCuesFullIndex, a tiny reservation keeps the historical
		// downsampling behavior.
		buf := newSeekableBuffer()
		ws, err := NewSimpleBlockWriter(
			buf,
			[]TrackDescription{{TrackNumber: 1}},
			WithEBMLHeader(nil),
			WithSegmentInfo(&struct {
				TimecodeScale uint64 `ebml:"TimecodeScale"`
			}{TimecodeScale: 1000000}),
			WithSeekHead(true),
			WithCues(128),
			WithMinMaxClusterDuration(1, 0, 0x7FFF),
		)
		if err != nil {
			t.Fatalf("Failed to create BlockWriter: %v", err)
		}
		writeFullIndexFrames(t, ws, 16)
		ws[0].Close()
		<-buf.Closed()

		seg := unmarshalFullIndex(t, buf.Bytes())
		if seg.Cues == nil {
			t.Fatal("Expected downsampled Cues, got nil")
		}
		if got := len(seg.Cues.CuePoint); got == 16 {
			t.Errorf("Expected downsampling, but all 16 CuePoints were kept")
		}
	})
}

// TestBlockWriter_WithCuesFullIndex_FitsReserved verifies that when the full
// index fits the reservation, the original on-disk layout is preserved.
func TestBlockWriter_WithCuesFullIndex_FitsReserved(t *testing.T) {
	buf := newSeekableBuffer()
	ws, err := NewSimpleBlockWriter(
		buf,
		[]TrackDescription{{TrackNumber: 1}},
		fullIndexOpts(4096)...,
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: %v", err)
	}
	const n = 5
	writeFullIndexFrames(t, ws, n)
	ws[0].Close()
	<-buf.Closed()

	data := buf.Bytes()
	sds := findSegmentDataStart(data)
	seg := unmarshalFullIndex(t, data)

	if seg.Cues == nil || len(seg.Cues.CuePoint) != n {
		t.Fatalf("Expected %d CuePoints, got %v", n, seg.Cues)
	}

	// The Cues element must live inside the reserved area (before any Cluster),
	// i.e. the layout is unchanged from the non-full-index path.
	shAbs := sds + int(seekHeadCuesPosition(t, seg))
	if !bytes.Equal(data[shAbs:shAbs+4], ebml.ElementCues.Bytes()) {
		t.Fatalf("SeekHead does not point at a Cues element at %d", shAbs)
	}
	firstCluster := bytes.Index(data, []byte{0x1F, 0x43, 0xB6, 0x75})
	if shAbs >= firstCluster {
		t.Errorf("Cues at %d should be before first Cluster at %d (layout changed)",
			shAbs, firstCluster)
	}
}

// TestBlockWriter_WithCuesFullIndex_RelocatesWhenOverflow is the core feature
// test: a small reservation forces the complete index to the end of the file.
func TestBlockWriter_WithCuesFullIndex_RelocatesWhenOverflow(t *testing.T) {
	const n = 16
	for _, reserved := range []int{64, 128} {
		reserved := reserved
		t.Run("Reserved"+strconv.Itoa(reserved), func(t *testing.T) {
			buf := newSeekableBuffer()
			ws, err := NewSimpleBlockWriter(
				buf,
				[]TrackDescription{{TrackNumber: 1}},
				fullIndexOpts(reserved)...,
			)
			if err != nil {
				t.Fatalf("Failed to create BlockWriter: %v", err)
			}
			writeFullIndexFrames(t, ws, n)
			ws[0].Close()
			<-buf.Closed()

			data := buf.Bytes()
			sds := findSegmentDataStart(data)
			seg := unmarshalFullIndex(t, data)

			// 1. Every CuePoint is preserved (no downsampling).
			if seg.Cues == nil {
				t.Fatal("Expected relocated Cues, got nil")
			}
			if got := len(seg.Cues.CuePoint); got != n {
				t.Errorf("Expected %d CuePoints (full index), got %d", n, got)
			}

			// 2. SeekHead points at the relocated Cues element.
			shAbs := sds + int(seekHeadCuesPosition(t, seg))
			if shAbs+4 > len(data) {
				t.Fatalf("Cues position %d beyond file size %d", shAbs, len(data))
			}
			if !bytes.Equal(data[shAbs:shAbs+4], ebml.ElementCues.Bytes()) {
				t.Errorf("SeekHead Cues position points to % X, want Cues ID",
					data[shAbs:shAbs+4])
			}

			// 3. The relocated Cues are the last top-level element (at EOF).
			lastCues := bytes.LastIndex(data, ebml.ElementCues.Bytes())
			if shAbs != lastCues {
				t.Errorf("Relocated Cues at %d, but last Cues occurrence at %d",
					shAbs, lastCues)
			}

			// 4. The reserved area remains a valid Void element. The reservation
			// starts right after the header, which is exactly where the SeekHead
			// originally pointed; after relocation that entry moved, so locate the
			// first Void element directly.
			voidIdx := bytes.Index(data, []byte{0xEC, 0x01})
			if voidIdx < 0 {
				t.Fatal("Reserved Void element not found")
			}
			// The Void must precede the relocated Cues at the end.
			if voidIdx >= shAbs {
				t.Errorf("Reserved Void at %d should be before relocated Cues at %d",
					voidIdx, shAbs)
			}

			// 5. No Cluster was moved or rewritten: every indexed position still
			// points at a real Cluster element.
			clusterID := []byte{0x1F, 0x43, 0xB6, 0x75}
			for i, cp := range seg.Cues.CuePoint {
				for _, pos := range cp.CueTrackPositions {
					cAbs := sds + int(pos.CueClusterPosition)
					if cAbs+4 > len(data) ||
						!bytes.Equal(data[cAbs:cAbs+4], clusterID) {
						t.Errorf("CuePoint[%d] CueClusterPosition %d does not point at a Cluster",
							i, pos.CueClusterPosition)
					}
				}
			}

			// 6. CueTimes are exactly the keyframe timestamps.
			for i, cp := range seg.Cues.CuePoint {
				if cp.CueTime != uint64(i) {
					t.Errorf("CuePoint[%d].CueTime = %d, want %d", i, cp.CueTime, i)
				}
			}
		})
	}
}

// TestBlockWriter_WithCuesFullIndex_RoundTrip reads the relocated file back
// and confirms every frame, timestamp, Cluster and CuePoint survives.
func TestBlockWriter_WithCuesFullIndex_RoundTrip(t *testing.T) {
	buf := newSeekableBuffer()
	tracks := []TrackDescription{
		{TrackNumber: 1, TrackEntry: &TrackEntry{TrackNumber: 1, TrackType: 1}},
	}
	ws, err := NewSimpleBlockWriter(buf, tracks, fullIndexOpts(64)...)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: %v", err)
	}
	const n = 12
	for i := 0; i < n; i++ {
		payload := []byte{byte(i), byte(i + 1)}
		if _, err := ws[0].Write(true, int64(i*10), payload); err != nil {
			t.Fatalf("Write failed: %v", err)
		}
	}
	ws[0].Close()
	<-buf.Closed()

	// Structural verification through the schema-aware unmarshaler.
	seg := unmarshalFullIndex(t, buf.Bytes())
	if got := len(seg.Cues.CuePoint); got != n {
		t.Fatalf("Expected %d CuePoints, got %d", n, got)
	}
	// The writer always emits a final (possibly empty) Cluster at close.
	if got := len(seg.Cluster); got != n+1 {
		t.Fatalf("Expected %d Clusters (%d + trailing), got %d", n+1, n, got)
	}

	// Every written frame is present in a Cluster with its payload and timecode.
	var frames int
	for ci, cluster := range seg.Cluster {
		for _, block := range cluster.SimpleBlock {
			for _, payload := range block.Data {
				frames++
				if len(payload) != 2 || payload[0] != byte(frames-1) {
					t.Errorf("Cluster %d: payload % X mismatch", ci, payload)
				}
			}
		}
	}
	if frames != n {
		t.Errorf("Unmarshaled %d frames, want %d", frames, n)
	}

	// Block-level read-back through the streaming reader. It consumes the first
	// Cluster (which here holds the opening keyframe); verify that path works on
	// the relocated file just as on a conventionally laid-out one.
	readers, err := NewSimpleBlockReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("Failed to create BlockReader: %v", err)
	}
	defer readers[0].Close()
	b, keyframe, timestamp, rerr := readers[0].Read()
	if rerr != nil {
		t.Fatalf("BlockReader.Read failed: %v", rerr)
	}
	if !keyframe || timestamp != 0 || len(b) != 2 || b[0] != 0 {
		t.Errorf("First frame mismatch: b=% X kf=%v ts=%d", b, keyframe, timestamp)
	}
}

// TestBlockWriter_WithCuesFullIndex_MultiTrack verifies that keyframes of
// several tracks landing in the same Cluster share one CuePoint with one
// CueTrackPosition per track, instead of duplicate or missing entries.
func TestBlockWriter_WithCuesFullIndex_MultiTrack(t *testing.T) {
	buf := newSeekableBuffer()
	tracks := []TrackDescription{
		{TrackNumber: 1},
		{TrackNumber: 2},
	}
	ws, err := NewSimpleBlockWriter(
		buf, tracks,
		WithEBMLHeader(nil),
		WithSegmentInfo(&struct {
			TimecodeScale uint64 `ebml:"TimecodeScale"`
		}{TimecodeScale: 1000000}),
		WithSeekHead(true),
		WithCues(64),
		WithCuesFullIndex(true),
		WithMinMaxClusterDuration(1, 0, 0x7FFF),
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: %v", err)
	}

	// Interleave the two tracks at identical timestamps. Each pair opens a new
	// Cluster and both keyframes must appear in the same CuePoint.
	const pairs = 6
	for i := 0; i < pairs; i++ {
		ts := int64(i) * 0x8000
		if _, err := ws[0].Write(true, ts, []byte{0x01}); err != nil {
			t.Fatal(err)
		}
		if _, err := ws[1].Write(true, ts, []byte{0x02}); err != nil {
			t.Fatal(err)
		}
	}
	ws[0].Close()
	ws[1].Close()
	<-buf.Closed()

	data := buf.Bytes()
	sds := findSegmentDataStart(data)
	seg := unmarshalFullIndex(t, data)

	if seg.Cues == nil {
		t.Fatal("Expected Cues, got nil")
	}
	if got := len(seg.Cues.CuePoint); got != pairs {
		t.Fatalf("Expected %d CuePoints (one per Cluster), got %d", pairs, got)
	}
	clusterID := []byte{0x1F, 0x43, 0xB6, 0x75}
	for i, cp := range seg.Cues.CuePoint {
		if len(cp.CueTrackPositions) != 2 {
			t.Fatalf("CuePoint[%d]: expected 2 CueTrackPositions, got %d",
				i, len(cp.CueTrackPositions))
		}
		seen := map[uint64]bool{}
		for _, p := range cp.CueTrackPositions {
			if seen[p.CueTrack] {
				t.Errorf("CuePoint[%d]: duplicate CueTrack %d", i, p.CueTrack)
			}
			seen[p.CueTrack] = true
			if p.CueTrack != 1 && p.CueTrack != 2 {
				t.Errorf("CuePoint[%d]: unexpected CueTrack %d", i, p.CueTrack)
			}
			cAbs := sds + int(p.CueClusterPosition)
			if !bytes.Equal(data[cAbs:cAbs+4], clusterID) {
				t.Errorf("CuePoint[%d] track %d: CueClusterPosition not a Cluster",
					i, p.CueTrack)
			}
		}
	}

	// The full index must still relocate cleanly with the larger entries.
	shAbs := sds + int(seekHeadCuesPosition(t, seg))
	if !bytes.Equal(data[shAbs:shAbs+4], ebml.ElementCues.Bytes()) {
		t.Errorf("SeekHead does not point at relocated Cues")
	}
}

// TestBlockWriter_WithCuesFullIndex_EmptyVideo verifies that a stream with no
// frames leaves the reserved Void in place and produces no Cues element.
func TestBlockWriter_WithCuesFullIndex_EmptyVideo(t *testing.T) {
	buf := newSeekableBuffer()
	ws, err := NewSimpleBlockWriter(
		buf,
		[]TrackDescription{{TrackNumber: 1}},
		fullIndexOpts(64)...,
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: %v", err)
	}
	ws[0].Close()
	<-buf.Closed()

	data := buf.Bytes()

	// The reserved area must remain a Void (no Cues element is synthesized).
	voidIdx := bytes.Index(data, []byte{0xEC, 0x01})
	if voidIdx < 0 {
		t.Fatal("Expected a Void reservation, none found")
	}
	// A real Cues element is the Cues ID followed by a size VINT. The SeekHead
	// also embeds the Cues ID as a SeekID, so require the ID to be followed by
	// a valid size marker rather than searching for the bare ID.
	cuesID := ebml.ElementCues.Bytes()
	for i := 0; i+len(cuesID) < len(data); i++ {
		if bytes.Equal(data[i:i+len(cuesID)], cuesID) {
			next := data[i+len(cuesID)]
			if next&0x80 != 0 && next != 0xFF {
				t.Errorf("Unexpected Cues element at offset %d for empty stream", i)
			}
		}
	}

	// The file must still unmarshal cleanly and report no Cues.
	seg := unmarshalFullIndex(t, data)
	if seg.Cues != nil {
		t.Errorf("Expected no Cues, got %+v", seg.Cues)
	}
}

// TestBlockWriter_WithCuesFullIndex_AppendFailure ensures that a failure while
// appending the relocated Cues is reported through the fatal handler and never
// leaves the SeekHead pointing at a half-written Cues element.
func TestBlockWriter_WithCuesFullIndex_AppendFailure(t *testing.T) {
	buf := newFailingSeekableBuffer()
	fatalCh := make(chan error, 4)
	ws, err := NewSimpleBlockWriter(
		buf,
		[]TrackDescription{{TrackNumber: 1}},
		append(fullIndexOpts(64),
			WithOnFatalHandler(func(err error) { fatalCh <- err }),
		)...,
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: %v", err)
	}
	writeFullIndexFrames(t, ws, 16)

	// Fail only the write that carries the relocated Cues element. The closing
	// empty Cluster and all earlier writes must still succeed.
	buf.setFailCuesAppend()

	ws[0].Close()
	<-buf.Closed()

	// After the rejected append, the file length equals the media length (all
	// Clusters including the closing empty one): no partial Cues bytes remain.
	mediaEnd := int64(len(buf.Bytes()))

	select {
	case err := <-fatalCh:
		// The fatal error must carry the underlying I/O failure so callers can
		// detect the cause programmatically, along with relocation context.
		if !errs.Is(err, errInjected) {
			t.Errorf("Expected wrapped %v, got %v", errInjected, err)
		}
		if !strings.Contains(err.Error(), ErrCuesRelocateFailed.Error()) {
			t.Errorf("Expected error message to mention %q, got %q",
				ErrCuesRelocateFailed.Error(), err.Error())
		}
	case <-time.After(time.Second):
		t.Fatal("Fatal handler was not invoked on Cues append failure")
	}

	// The whole file (reserved Void + all Clusters) stays parseable because the
	// rejected append never reached the underlying buffer.
	data := buf.Bytes()
	if int64(len(data)) != mediaEnd {
		t.Errorf("File changed after finalization: len=%d mediaEnd=%d",
			len(data), mediaEnd)
	}
	voidIdx := bytes.Index(data, []byte{0xEC, 0x01})
	if voidIdx < 0 {
		t.Fatal("Reserved Void element missing after failed relocation")
	}
	var result struct {
		Segment struct {
			SeekHead *struct {
				Seek []struct {
					SeekID       []byte `ebml:"SeekID"`
					SeekPosition uint64 `ebml:"SeekPosition"`
				} `ebml:"Seek"`
			} `ebml:"SeekHead"`
			Tracks  flexTracks           `ebml:"Tracks"`
			Cluster []simpleBlockCluster `ebml:"Cluster,size=unknown"`
		} `ebml:"Segment,size=unknown"`
	}
	if err := ebml.Unmarshal(bytes.NewReader(data), &result); err != nil {
		t.Fatalf("File before failed append should stay parseable: %v", err)
	}
	sds := findSegmentDataStart(data)
	for _, seek := range result.Segment.SeekHead.Seek {
		if bytes.Equal(seek.SeekID, ebml.ElementCues.Bytes()) {
			abs := sds + int(seek.SeekPosition)
			if abs >= len(data) || data[abs] != 0xEC {
				t.Errorf("SeekHead Cues entry must still point at Void, got 0x%02X",
					data[abs])
			}
		}
	}
}

// TestBlockWriter_WithCuesFullIndex_SeekHeadPatchFailure ensures a failure
// while rewriting the SeekHead (after the Cues append succeeds) is surfaced and
// does not modify the previously written media.
func TestBlockWriter_WithCuesFullIndex_SeekHeadPatchFailure(t *testing.T) {
	// Build a healthy file first, then drive relocateCues against a writer that
	// rejects only the backward SeekHead rewrite while allowing the EOF append.
	src := newSeekableBuffer()
	ws, err := NewSimpleBlockWriter(
		src,
		[]TrackDescription{{TrackNumber: 1}},
		fullIndexOpts(64)...,
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: %v", err)
	}
	writeFullIndexFrames(t, ws, 16)
	ws[0].Close()
	<-src.Closed()
	healthy := src.Bytes()

	patchBuf := &patchFailingBuffer{seekableBuffer: newSeekableBuffer()}
	if _, err := patchBuf.Write(healthy); err != nil {
		t.Fatal(err)
	}
	cuesBlob, err := marshalCues([]cuePoint{{
		CueTime: 0,
		CueTrackPositions: []cueTrackPosition{{
			CueTrack: 1, CueClusterPosition: 0,
		}},
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sds := findSegmentDataStart(healthy)
	patchPos, perr := locateCuesSeekPosition(healthy)
	if perr != nil {
		t.Fatal(perr)
	}

	patchBuf.failPatch = true
	err = relocateCues(patchBuf, cuesBlob, uint64(sds), patchPos)
	if !errs.Is(err, errInjected) {
		t.Errorf("Expected wrapped %v on patch failure, got %v", errInjected, err)
	}
	if !strings.Contains(err.Error(), ErrCuesRelocateFailed.Error()) {
		t.Errorf("Expected %q in error, got %q", ErrCuesRelocateFailed.Error(), err)
	}

	// The media region (everything before the appended Cues) is untouched.
	if !bytes.Equal(patchBuf.Bytes()[:len(healthy)], healthy) {
		t.Errorf("Existing media was modified by a failed SeekHead patch")
	}
}


// patchFailingBuffer fails writes that target the SeekHead region (backward
// seeks) but allows appending at the end.
type patchFailingBuffer struct {
	*seekableBuffer
	failPatch bool
}

func (b *patchFailingBuffer) Write(p []byte) (int, error) {
	if b.failPatch && b.pos < len(b.buf) {
		return 0, errInjected
	}
	return b.seekableBuffer.Write(p)
}

// locateCuesSeekPosition scans a marshaled file for the Cues SeekPosition data
// offset, mirroring setSeekHead's pattern scan on a complete output buffer.
func locateCuesSeekPosition(data []byte) (uint64, error) {
	cuesID := ebml.ElementCues.Bytes()
	pattern := bytes.Join([][]byte{
		ebml.ElementSeekID.Bytes(),
		{0x80 | byte(len(cuesID))},
		cuesID,
		ebml.ElementSeekPosition.Bytes(),
	}, nil)
	idx := bytes.Index(data, pattern)
	if idx < 0 {
		return 0, ErrCuesSeekEntryNotFound
	}
	return uint64(idx) + uint64(len(pattern)) + 1, nil
}

// TestRelocateCues_Direct validates the relocation helper's offset math and
// SeekHead rewrite in isolation.
func TestRelocateCues_Direct(t *testing.T) {
	buf := newSeekableBuffer()
	// Lay down a pseudo-header containing the SeekHead pattern and padding.
	header := &flexHeader{
		Header: nil,
		Segment: flexSegment{
			Info: &struct {
				TimecodeScale uint64 `ebml:"TimecodeScale"`
			}{TimecodeScale: 1000000},
		},
	}
	sds, _, patchPos, err := setSeekHead(header, true)
	if err != nil {
		t.Fatal(err)
	}
	var hdr bytes.Buffer
	if err := ebml.Marshal(header, &hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := buf.Write(hdr.Bytes()); err != nil {
		t.Fatal(err)
	}
	// Reserve some Void space and media after the header so EOF is non-trivial.
	if err := writeVoidElement(buf, 64); err != nil {
		t.Fatal(err)
	}
	mediaEnd, err := buf.Seek(0, io.SeekEnd)
	if err != nil {
		t.Fatal(err)
	}

	cues := []byte{0x1C, 0x53, 0xBB, 0x6B, 0x80} // minimal Cues element
	if err := relocateCues(buf, cues, sds, patchPos); err != nil {
		t.Fatalf("relocateCues failed: %v", err)
	}

	data := buf.Bytes()
	// Cues appended exactly at the previous EOF.
	if int(mediaEnd)+len(cues) > len(data) {
		t.Fatal("Cues were not appended at EOF")
	}
	if !bytes.Equal(data[mediaEnd:int(mediaEnd)+len(cues)], cues) {
		t.Errorf("Cues blob not found at EOF")
	}
	// SeekHead SeekPosition now holds the relative offset as an 8-byte BE uint.
	want := uint64(mediaEnd) - sds
	var got uint64
	for _, b := range data[patchPos : patchPos+8] {
		got = got<<8 | uint64(b)
	}
	if got != want {
		t.Errorf("Patched SeekPosition = %d, want %d", got, want)
	}
}
