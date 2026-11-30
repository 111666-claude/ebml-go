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

package webm

import (
	"bytes"
	"testing"

	"github.com/at-wat/ebml-go"
	"github.com/at-wat/ebml-go/internal/buffercloser"
	"github.com/at-wat/ebml-go/mkvcore"
)

// End-to-end check through the public WebM API and the default block
// interceptor: contiguous audio frames of varying sizes are stored as one
// EBML-laced SimpleBlock and read back unchanged.
func TestBlockWriter_EBMLLacing(t *testing.T) {
	buf := buffercloser.New()

	tracks := []TrackEntry{
		{
			Name:        "Audio",
			TrackNumber: 1,
			TrackUID:    1,
			CodecID:     "A_OPUS",
			TrackType:   2,
			Audio: &Audio{
				SamplingFrequency: 48000.0,
				Channels:          2,
			},
		},
	}
	ws, err := NewSimpleBlockWriter(buf, tracks, mkvcore.WithEBMLLacing(20, 4))
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: %v", err)
	}

	frames := [][]byte{
		bytes.Repeat([]byte{0xA1}, 2),
		bytes.Repeat([]byte{0xA2}, 16),
		bytes.Repeat([]byte{0xA3}, 64),
	}
	for i, b := range frames {
		if _, err := ws[0].Write(true, int64(i*20), b); err != nil {
			t.Fatalf("Failed to Write frame %d: %v", i, err)
		}
	}
	ws[0].Close()
	<-buf.Closed()

	var result struct {
		Segment struct {
			Cluster []Cluster `ebml:"Cluster,size=unknown"`
		} `ebml:"Segment,size=unknown"`
	}
	if err := ebml.Unmarshal(bytes.NewReader(buf.Bytes()), &result); err != nil {
		t.Fatalf("Failed to Unmarshal resultant binary: %v", err)
	}

	nBlocks := 0
	var laced *ebml.Block
	for i := range result.Segment.Cluster {
		for j := range result.Segment.Cluster[i].SimpleBlock {
			nBlocks++
			b := &result.Segment.Cluster[i].SimpleBlock[j]
			if b.TrackNumber == 1 {
				laced = b
			}
		}
	}
	if nBlocks != 1 {
		t.Fatalf("Expected 1 on-disk Block for 3 grouped frames, got %d", nBlocks)
	}
	if laced == nil {
		t.Fatal("No Block for track 1")
	}
	if laced.Lacing != ebml.LacingEBML {
		t.Errorf("Expected EBML lacing, got %d", laced.Lacing)
	}
	if laced.Timecode != 0 {
		t.Errorf("Expected Block timecode 0, got %d", laced.Timecode)
	}
	if len(laced.Data) != 3 {
		t.Fatalf("Expected 3 frames in Block, got %d", len(laced.Data))
	}
	for i, want := range frames {
		if !bytes.Equal(laced.Data[i], want) {
			t.Errorf("Frame %d mismatch, expected %d bytes, got %v", i, len(want), laced.Data[i])
		}
	}
}

// Interleaved audio and video frames through the default sorting interceptor
// must keep per-track groups intact while preserving global Block ordering.
func TestBlockWriter_EBMLLacing_MultiTrack(t *testing.T) {
	buf := buffercloser.New()

	tracks := []TrackEntry{
		{
			Name:        "Video",
			TrackNumber: 1,
			TrackUID:    1,
			CodecID:     "V_VP8",
			TrackType:   1,
			Video:       &Video{PixelWidth: 16, PixelHeight: 16},
		},
		{
			Name:        "Audio",
			TrackNumber: 2,
			TrackUID:    2,
			CodecID:     "A_OPUS",
			TrackType:   2,
			Audio:       &Audio{SamplingFrequency: 48000.0, Channels: 2},
		},
	}
	ws, err := NewSimpleBlockWriter(buf, tracks, mkvcore.WithEBMLLacing(10, 8))
	if err != nil {
		t.Fatalf("Failed to create BlockWriter: %v", err)
	}

	// Audio: three contiguous frames at t=0,10,20.
	for _, ts := range []int64{0, 10, 20} {
		if _, err := ws[1].Write(true, ts, []byte{byte(ts), 0xCD}); err != nil {
			t.Fatal(err)
		}
	}
	// Video frame interleaved at t=15 splits the audio group.
	if _, err := ws[0].Write(true, 15, []byte{0xEE, 0xFF}); err != nil {
		t.Fatal(err)
	}
	ws[0].Close()
	ws[1].Close()
	<-buf.Closed()

	var result struct {
		Segment struct {
			Cluster []Cluster `ebml:"Cluster,size=unknown"`
		} `ebml:"Segment,size=unknown"`
	}
	if err := ebml.Unmarshal(bytes.NewReader(buf.Bytes()), &result); err != nil {
		t.Fatalf("Failed to Unmarshal: %v", err)
	}

	type expect struct {
		track   uint64
		nFrames int
		lacing  ebml.LacingMode
	}
	var got []expect
	for _, c := range result.Segment.Cluster {
		for _, b := range c.SimpleBlock {
			got = append(got, expect{b.TrackNumber, len(b.Data), b.Lacing})
		}
	}
	// Audio t=0,10 grouped (Fixed, equal sizes), video t=15 single, audio t=20
	// single. Sorted by timestamp by the default interceptor.
	want := []expect{
		{2, 2, ebml.LacingFixed},
		{1, 1, ebml.LacingNo},
		{2, 1, ebml.LacingNo},
	}
	if len(got) != len(want) {
		t.Fatalf("Expected %d Blocks, got %d (%v)", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Block %d: expected %+v, got %+v", i, want[i], got[i])
		}
	}
}
