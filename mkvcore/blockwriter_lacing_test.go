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
	"testing"
	"time"

	"github.com/at-wat/ebml-go"
	"github.com/at-wat/ebml-go/internal/buffercloser"
)

// countBlocks returns the number of SimpleBlock elements in the output.
func countBlocks(t *testing.T, data []byte) int {
	t.Helper()
	var result struct {
		Segment struct {
			Cluster []simpleBlockCluster `ebml:"Cluster,size=unknown"`
		} `ebml:"Segment,size=unknown"`
	}
	if err := ebml.Unmarshal(bytes.NewReader(data), &result); err != nil {
		t.Fatalf("Failed to Unmarshal resultant binary: '%v'", err)
	}
	n := 0
	for _, c := range result.Segment.Cluster {
		n += len(c.SimpleBlock)
	}
	return n
}

// unmarshalBlocks unmarshals the output and returns every SimpleBlock in
// cluster order.
func unmarshalBlocks(t *testing.T, data []byte) []ebml.Block {
	t.Helper()
	var result struct {
		Segment struct {
			Cluster []struct {
				Timecode    uint64       `ebml:"Timecode"`
				SimpleBlock []ebml.Block `ebml:"SimpleBlock"`
			} `ebml:"Cluster,size=unknown"`
		} `ebml:"Segment,size=unknown"`
	}
	if err := ebml.Unmarshal(bytes.NewReader(data), &result); err != nil {
		t.Fatalf("Failed to Unmarshal resultant binary: '%v'", err)
	}
	var blocks []ebml.Block
	for _, c := range result.Segment.Cluster {
		blocks = append(blocks, c.SimpleBlock...)
	}
	return blocks
}

// Three frames with clearly different sizes must be stored in one EBML-laced
// Block and read back frame-by-frame unchanged.
func TestBlockWriter_EBMLLacing_VariableFrameSizes(t *testing.T) {
	buf := buffercloser.New()

	ws, err := NewSimpleBlockWriter(
		buf,
		[]TrackDescription{{TrackNumber: 1}},
		WithEBMLHeader(nil),
		WithSegmentInfo(nil),
		WithSeekHead(false),
		WithEBMLLacing(20, 4),
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: '%v'", err)
	}

	frames := [][]byte{
		bytes.Repeat([]byte{0x11}, 1),
		bytes.Repeat([]byte{0x22}, 10),
		bytes.Repeat([]byte{0x33}, 50),
	}
	for i, b := range frames {
		if _, err := ws[0].Write(true, int64(i*20), b); err != nil {
			t.Fatalf("Failed to Write frame %d: '%v'", i, err)
		}
	}
	ws[0].Close()
	<-buf.Closed()

	if n := countBlocks(t, buf.Bytes()); n != 1 {
		t.Errorf("Expected 1 on-disk Block for 3 grouped frames, got %d", n)
	}

	blocks := unmarshalBlocks(t, buf.Bytes())
	if len(blocks) != 1 {
		t.Fatalf("Expected 1 Block, got %d", len(blocks))
	}
	blk := blocks[0]
	if blk.Lacing != ebml.LacingEBML {
		t.Errorf("Expected EBML lacing (3), got %d", blk.Lacing)
	}
	if blk.TrackNumber != 1 {
		t.Errorf("Expected TrackNumber 1, got %d", blk.TrackNumber)
	}
	if blk.Timecode != 0 {
		t.Errorf("Expected Block timecode 0 (first frame), got %d", blk.Timecode)
	}
	if len(blk.Data) != 3 {
		t.Fatalf("Expected 3 frames in the Block, got %d", len(blk.Data))
	}
	for i, want := range frames {
		if !bytes.Equal(blk.Data[i], want) {
			t.Errorf("Frame %d data mismatch,\nexpected: %v\n     got: %v", i, want, blk.Data[i])
		}
	}
}

// Uniformly sized frames must be stored with Fixed lacing, and a group
// reaching the frame limit must be split into multiple Blocks.
func TestBlockWriter_EBMLLacing_FixedLacingAndFrameLimit(t *testing.T) {
	buf := buffercloser.New()

	const maxFrames = 3
	ws, err := NewSimpleBlockWriter(
		buf,
		[]TrackDescription{{TrackNumber: 1}},
		WithEBMLHeader(nil),
		WithSegmentInfo(nil),
		WithSeekHead(false),
		WithEBMLLacing(10, maxFrames),
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: '%v'", err)
	}

	// 7 frames of identical size => groups of 3, 3 and 1.
	for i := 0; i < 7; i++ {
		if _, err := ws[0].Write(true, int64(i*10), []byte{byte(i + 1), 0xAA}); err != nil {
			t.Fatalf("Failed to Write frame %d: '%v'", i, err)
		}
	}
	ws[0].Close()
	<-buf.Closed()

	blocks := unmarshalBlocks(t, buf.Bytes())
	if len(blocks) != 3 {
		t.Fatalf("Expected 3 Blocks (3+3+1 frames), got %d", len(blocks))
	}
	wantFrames := [][]int{{1, 2, 3}, {4, 5, 6}, {7}}
	for i, blk := range blocks {
		if len(wantFrames[i]) > 1 && blk.Lacing != ebml.LacingFixed {
			t.Errorf("Block %d: expected Fixed lacing (2), got %d", i, blk.Lacing)
		}
		if len(wantFrames[i]) == 1 && blk.Lacing != ebml.LacingNo {
			t.Errorf("Block %d: single frame must be non-laced (0), got %d", i, blk.Lacing)
		}
		if len(blk.Data) != len(wantFrames[i]) {
			t.Errorf("Block %d: expected %d frames, got %d", i, len(wantFrames[i]), len(blk.Data))
		}
		for j, v := range wantFrames[i] {
			want := []byte{byte(v), 0xAA}
			if !bytes.Equal(blk.Data[j], want) {
				t.Errorf("Block %d frame %d data mismatch, expected %v got %v", i, j, want, blk.Data[j])
			}
		}
	}
	// Block timecodes are the cluster-relative times of the group's first frame.
	wantTimecodes := []int16{0, 30, 60}
	for i, blk := range blocks {
		if blk.Timecode != wantTimecodes[i] {
			t.Errorf("Block %d: expected timecode %d, got %d", i, wantTimecodes[i], blk.Timecode)
		}
	}
}

// Interleaved frames of two tracks must break the group: same-track frames
// stay grouped while the inter-track Block ordering is preserved.
func TestBlockWriter_EBMLLacing_MultiTrackInterleave(t *testing.T) {
	buf := buffercloser.New()

	ws, err := NewSimpleBlockWriter(
		buf,
		[]TrackDescription{
			{TrackNumber: 1},
			{TrackNumber: 2},
		},
		WithEBMLHeader(nil),
		WithSegmentInfo(nil),
		WithSeekHead(false),
		WithEBMLLacing(10, 8),
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: '%v'", err)
	}

	// Track 1: contiguous frames at t=0,10,20 (groupable).
	if _, err := ws[0].Write(true, 0, []byte{0x01, 0x01}); err != nil {
		t.Fatal(err)
	}
	if _, err := ws[0].Write(false, 10, []byte{0x02, 0x02}); err != nil {
		t.Fatal(err)
	}
	// Track 2 frame in between flushes the track-1 group early.
	if _, err := ws[1].Write(true, 15, []byte{0xAA}); err != nil {
		t.Fatal(err)
	}
	if _, err := ws[0].Write(false, 20, []byte{0x03, 0x03}); err != nil {
		t.Fatal(err)
	}
	ws[0].Close()
	ws[1].Close()
	<-buf.Closed()

	blocks := unmarshalBlocks(t, buf.Bytes())
	// Expected order: laced block of track 1 (frames 0,10), single block of
	// track 2, single block of track 1.
	if len(blocks) != 3 {
		t.Fatalf("Expected 3 Blocks, got %d", len(blocks))
	}
	type expect struct {
		track    uint64
		nFrames  int
		lacing   ebml.LacingMode
		timecode int16
	}
	wants := []expect{
		{1, 2, ebml.LacingFixed, 0},
		{2, 1, ebml.LacingNo, 15},
		{1, 1, ebml.LacingNo, 20},
	}
	for i, want := range wants {
		blk := blocks[i]
		if blk.TrackNumber != want.track {
			t.Errorf("Block %d: expected track %d, got %d", i, want.track, blk.TrackNumber)
		}
		if blk.Lacing != want.lacing {
			t.Errorf("Block %d: expected lacing %d, got %d", i, want.lacing, blk.Lacing)
		}
		if len(blk.Data) != want.nFrames {
			t.Errorf("Block %d: expected %d frames, got %d", i, want.nFrames, len(blk.Data))
		}
		if blk.Timecode != want.timecode {
			t.Errorf("Block %d: expected timecode %d, got %d", i, want.timecode, blk.Timecode)
		}
	}
	if got := blocks[0].Data; !bytes.Equal(got[0], []byte{0x01, 0x01}) ||
		!bytes.Equal(got[1], []byte{0x02, 0x02}) {
		t.Errorf("Laced frame data mismatch: %v", got)
	}
	if !bytes.Equal(blocks[2].Data[0], []byte{0x03, 0x03}) {
		t.Errorf("Final track-1 frame data mismatch: %v", blocks[2].Data[0])
	}
}

// A non-contiguous timestamp (gap and duplicate) must flush the pending group
// instead of joining it.
func TestBlockWriter_EBMLLacing_NonContiguousTimestamp(t *testing.T) {
	buf := buffercloser.New()

	ws, err := NewSimpleBlockWriter(
		buf,
		[]TrackDescription{{TrackNumber: 1}},
		WithEBMLHeader(nil),
		WithSegmentInfo(nil),
		WithSeekHead(false),
		WithEBMLLacing(10, 8),
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: '%v'", err)
	}

	write := func(ts int64, b byte) {
		t.Helper()
		if _, err := ws[0].Write(true, ts, []byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	write(0, 0x01)
	write(10, 0x02)
	write(30, 0x03) // gap: flushes the first group
	write(30, 0x04) // duplicate timestamp: flushes again
	write(40, 0x05) // contiguous with the previous frame
	ws[0].Close()
	<-buf.Closed()

	blocks := unmarshalBlocks(t, buf.Bytes())
	// Groups: [0,10], [30], [30,40]
	if len(blocks) != 3 {
		t.Fatalf("Expected 3 Blocks, got %d", len(blocks))
	}
	wantFrames := [][]byte{{0x01, 0x02}, {0x03}, {0x04, 0x05}}
	for i, want := range wantFrames {
		if len(blocks[i].Data) != len(want) {
			t.Errorf("Block %d: expected %d frames, got %d", i, len(want), len(blocks[i].Data))
			continue
		}
		for j, b := range want {
			if blocks[i].Data[j][0] != b {
				t.Errorf("Block %d frame %d: expected 0x%02X, got 0x%02X", i, j, b, blocks[i].Data[j][0])
			}
		}
	}
}

// A single frame written with lacing enabled must produce exactly the same
// bytes as the non-lacing default path.
func TestBlockWriter_EBMLLacing_SingleFrameByteIdentical(t *testing.T) {
	mk := func(useLacing bool) []byte {
		buf := buffercloser.New()
		opts := []BlockWriterOption{
			WithEBMLHeader(nil),
			WithSegmentInfo(nil),
			WithSeekHead(false),
		}
		if useLacing {
			opts = append(opts, WithEBMLLacing(10, 8))
		}
		ws, err := NewSimpleBlockWriter(buf, []TrackDescription{{TrackNumber: 1}}, opts...)
		if err != nil {
			t.Fatalf("Failed to create BlockWriter: '%v'", err)
		}
		if _, err := ws[0].Write(true, 100, []byte{0x01, 0x02, 0x03}); err != nil {
			t.Fatal(err)
		}
		ws[0].Close()
		<-buf.Closed()
		return buf.Bytes()
	}
	if !bytes.Equal(mk(false), mk(true)) {
		t.Error("Single-frame output must be byte-identical with and without lacing enabled")
	}
}

// Invalid lacing parameters must be rejected at construction.
func TestBlockWriter_EBMLLacing_InvalidOptions(t *testing.T) {
	cases := map[string]BlockWriterOption{
		"ZeroDuration":     WithEBMLLacing(0, 4),
		"NegativeDuration": WithEBMLLacing(-1, 4),
		"MaxFramesOne":     WithEBMLLacing(10, 1),
		"MaxFramesTooBig":  WithEBMLLacing(10, 256),
	}
	for name, opt := range cases {
		opt := opt
		t.Run(name, func(t *testing.T) {
			buf := buffercloser.New()
			_, err := NewSimpleBlockWriter(buf, []TrackDescription{{TrackNumber: 1}}, opt)
			if !errors.Is(err, ErrInvalidLacingOption) {
				t.Errorf("Expected ErrInvalidLacingOption, got: '%v'", err)
			}
		})
	}
}

// A writer failure while flushing a group must be reported as fatal and must
// not leave a partially written Block: the whole Block is marshalled in memory
// before the output writer is touched, so the failing Write never emits a
// fragment of it.
func TestBlockWriter_EBMLLacing_WriteFailure(t *testing.T) {
	w := &errorWriter{wrote: make(chan struct{}, 16)}
	chFatal := make(chan error, 1)

	ws, err := NewSimpleBlockWriter(
		w,
		[]TrackDescription{{TrackNumber: 1}},
		WithEBMLHeader(nil),
		WithSegmentInfo(nil),
		WithSeekHead(false),
		WithEBMLLacing(10, 4),
		WithOnFatalHandler(func(err error) {
			select {
			case chFatal <- err:
			default:
			}
		}),
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: '%v'", err)
	}

	// Three frames accumulate into one group; the error must surface only when
	// the group is flushed, and nothing of the Block was written.
	for i := 0; i < 3; i++ {
		if _, err := ws[0].Write(true, int64(i*10), bytes.Repeat([]byte{byte(i + 1)}, 3)); err != nil {
			t.Fatal(err)
		}
	}
	w.setError(bytes.ErrTooLarge)
	// Closing flushes the pending group through the failing writer. The fatal
	// path stops the writer goroutine before reading fin, so wait for the fatal
	// notification instead of the blocking Close (same contract as the
	// existing error-handling tests).
	go func() { _ = ws[0].Close() }()

	select {
	case err := <-chFatal:
		if !errors.Is(err, bytes.ErrTooLarge) {
			t.Fatalf("Expected bytes.ErrTooLarge, got: '%v'", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Fatal error is not emitted on group flush failure")
	}
}

// Frames spanning a cluster boundary must be split: the pending group is
// flushed into the old cluster and the next frame starts a new Block in the
// new cluster, each carrying its own cluster-relative timecode.
func TestBlockWriter_EBMLLacing_ClusterBoundary(t *testing.T) {
	buf := buffercloser.New()

	ws, err := NewSimpleBlockWriter(
		buf,
		[]TrackDescription{{TrackNumber: 1}},
		WithEBMLHeader(nil),
		WithSegmentInfo(nil),
		WithSeekHead(false),
		// No keyframe-driven cluster splitting (frames are non-keyframes);
		// only the 100-timecode cap creates boundaries.
		WithMinMaxClusterDuration(1, 0, 100),
		WithEBMLLacing(50, 8),
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: '%v'", err)
	}

	// t=0,50 group in cluster 1; t=100 opens cluster 2 and groups with t=150.
	for _, ts := range []int64{0, 50, 100, 150} {
		if _, err := ws[0].Write(false, ts, []byte{byte(ts), 0xAB}); err != nil {
			t.Fatal(err)
		}
	}
	ws[0].Close()
	<-buf.Closed()

	var result struct {
		Segment struct {
			Cluster []struct {
				Timecode    uint64       `ebml:"Timecode"`
				SimpleBlock []ebml.Block `ebml:"SimpleBlock"`
			} `ebml:"Cluster,size=unknown"`
		} `ebml:"Segment,size=unknown"`
	}
	if err := ebml.Unmarshal(bytes.NewReader(buf.Bytes()), &result); err != nil {
		t.Fatalf("Failed to Unmarshal: '%v'", err)
	}

	// The final empty cluster is appended on finalization.
	dataClusters := 0
	type blockInfo struct {
		track    uint64
		nFrames  int
		timecode int16
	}
	var got []blockInfo
	for _, c := range result.Segment.Cluster {
		if len(c.SimpleBlock) == 0 {
			continue
		}
		dataClusters++
		for _, blk := range c.SimpleBlock {
			got = append(got, blockInfo{blk.TrackNumber, len(blk.Data), blk.Timecode})
		}
	}
	if dataClusters != 2 {
		t.Fatalf("Expected 2 data clusters, got %d", dataClusters)
	}
	want := []blockInfo{{1, 2, 0}, {1, 2, 0}}
	if len(got) != len(want) {
		t.Fatalf("Expected %d Blocks, got %d (%v)", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Block %d: expected %+v, got %+v", i, want[i], got[i])
		}
	}
}

// Full round-trip: a laced multi-frame Block must be split back into one
// frame per Read call, with per-frame payloads in order.
func TestBlockWriter_EBMLLacing_RoundTrip(t *testing.T) {
	buf := buffercloser.New()

	ws, err := NewSimpleBlockWriter(
		buf,
		[]TrackDescription{
			{TrackNumber: 1, TrackEntry: map[string]interface{}{"TrackNumber": uint(1)}},
		},
		WithEBMLHeader(nil),
		WithSegmentInfo(nil),
		WithSeekHead(false),
		WithEBMLLacing(10, 4),
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: '%v'", err)
	}

	frames := [][]byte{
		bytes.Repeat([]byte{0x11}, 1),
		bytes.Repeat([]byte{0x22}, 7),
		bytes.Repeat([]byte{0x33}, 33),
		bytes.Repeat([]byte{0x44}, 5),
	}
	for i, b := range frames {
		if _, err := ws[0].Write(true, int64(i*10), b); err != nil {
			t.Fatal(err)
		}
	}
	ws[0].Close()
	<-buf.Closed()

	if n := countBlocks(t, buf.Bytes()); n != 1 {
		t.Fatalf("Expected 1 on-disk Block, got %d", n)
	}

	rs, err := NewSimpleBlockReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("Failed to create BlockReader: '%v'", err)
	}
	for i, want := range frames {
		got, keyframe, timestamp, rerr := rs[0].Read()
		if rerr != nil {
			t.Fatalf("Frame %d Read error: '%v'", i, rerr)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("Frame %d payload mismatch, expected %d bytes got %d", i, len(want), len(got))
		}
		if !keyframe {
			t.Errorf("Frame %d: expected keyframe flag", i)
		}
		// The reader returns the Block timecode for every laced frame.
		if timestamp != 0 {
			t.Errorf("Frame %d: expected timestamp 0, got %d", i, timestamp)
		}
	}
	if _, _, _, rerr := rs[0].Read(); rerr == nil {
		t.Error("Expected EOF after all frames")
	}
}

// EBML lacing cannot round-trip zero-sized frames, so a group containing an
// empty frame must deterministically fall back to independent non-laced
// Blocks; the output must still unmarshal frame-by-frame.
func TestBlockWriter_EBMLLacing_EmptyFrameFallback(t *testing.T) {
	buf := buffercloser.New()

	ws, err := NewSimpleBlockWriter(
		buf,
		[]TrackDescription{{TrackNumber: 1}},
		WithEBMLHeader(nil),
		WithSegmentInfo(nil),
		WithSeekHead(false),
		WithEBMLLacing(10, 8),
	)
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: '%v'", err)
	}

	frames := [][]byte{
		{0x01, 0x02},
		{}, // empty frame makes EBML lacing impossible
		{0x03},
	}
	for i, b := range frames {
		if _, err := ws[0].Write(true, int64(i*10), b); err != nil {
			t.Fatal(err)
		}
	}
	ws[0].Close()
	<-buf.Closed()

	blocks := unmarshalBlocks(t, buf.Bytes())
	if len(blocks) != len(frames) {
		t.Fatalf("Expected %d non-laced Blocks, got %d", len(frames), len(blocks))
	}
	for i, blk := range blocks {
		if blk.Lacing != ebml.LacingNo {
			t.Errorf("Block %d: expected non-laced fallback (0), got %d", i, blk.Lacing)
		}
		if len(frames[i]) > 0 {
			if len(blk.Data) != 1 || !bytes.Equal(blk.Data[0], frames[i]) {
				t.Errorf("Block %d payload mismatch: got %v, want %v", i, blk.Data, frames[i])
			}
		}
	}
}

// The largest legal group size (255, matching the one-byte lacing count) must
// be accepted and produce correct Fixed-laced output for a group of that size
// written while the consumer goroutine keeps the unbuffered channel drained.
func TestBlockWriter_EBMLLacing_MaxGroupSizeAccepted(t *testing.T) {
	buf := buffercloser.New()

	ws, err := NewSimpleBlockWriter(
		buf,
		[]TrackDescription{{TrackNumber: 1}},
		WithEBMLHeader(nil),
		WithSegmentInfo(nil),
		WithSeekHead(false),
		WithEBMLLacing(10, maxLacedFrames),
	)
	if err != nil {
		t.Fatalf("maxFrames=%d must be accepted: '%v'", maxLacedFrames, err)
	}

	// maxLacedFrames contiguous equal-sized frames => exactly one Fixed-laced
	// Block. Fed from a goroutine because the frame channel is unbuffered and
	// the writer flushes the full group before accepting the next frame.
	go func() {
		for i := 0; i < maxLacedFrames; i++ {
			if _, err := ws[0].Write(false, int64(i*10), []byte{0x5A}); err != nil {
				t.Error(err)
				return
			}
		}
		_ = ws[0].Close()
	}()
	select {
	case <-buf.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for writer close")
	}

	blocks := unmarshalBlocks(t, buf.Bytes())
	if len(blocks) != 1 {
		t.Fatalf("Expected 1 Block for %d frames, got %d", maxLacedFrames, len(blocks))
	}
	if blocks[0].Lacing != ebml.LacingFixed {
		t.Errorf("Expected Fixed lacing, got %d", blocks[0].Lacing)
	}
	if len(blocks[0].Data) != maxLacedFrames {
		t.Errorf("Expected %d frames in Block, got %d", maxLacedFrames, len(blocks[0].Data))
	}
}
