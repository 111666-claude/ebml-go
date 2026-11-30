// Copyright 2020-2021 The ebml-go authors.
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
	"sync"
	"testing"
	"time"

	"github.com/at-wat/ebml-go"
	"github.com/at-wat/ebml-go/internal/buffercloser"
)

type blockReaderTestHeader struct {
	Segment flexSegment `ebml:"Segment"`
}

func marshalBlockReaderTestHeader(t *testing.T, input *blockReaderTestHeader) *bytes.Reader {
	t.Helper()
	buf := buffercloser.New()
	if err := ebml.Marshal(input, buf); err != nil {
		t.Fatalf("Failed to marshal test data: '%v'", err)
	}
	buf.Close()
	return bytes.NewReader(buf.Bytes())
}

func trackTwoWireTracks() flexTracks {
	return flexTracks{TrackEntry: []interface{}{
		map[string]interface{}{"TrackNumber": uint(1)},
		map[string]interface{}{"TrackNumber": uint(2)},
	}}
}

// TestBlockReader_BlockGroupKeyframe verifies the keyframe flag of
// BlockGroup blocks for every reference and ReferencePriority combination.
func TestBlockReader_BlockGroupKeyframe(t *testing.T) {
	newGroup := func(priority uint64, refs []int64, data byte) simpleBlockGroup {
		return simpleBlockGroup{
			Block: []ebml.Block{{
				TrackNumber: 1,
				Timecode:    0,
				Data:        [][]byte{{data}},
			}},
			ReferencePriority: priority,
			ReferenceBlock:    refs,
		}
	}

	testCases := map[string]struct {
		group             simpleBlockGroup
		expectedKeyframe  bool
		expectedTimestamp int64
	}{
		// No ReferenceBlock: the block can be decoded on its own, so it is a
		// keyframe regardless of ReferencePriority.
		"NoReference": {
			group:             newGroup(0, nil, 0x01),
			expectedKeyframe:  true,
			expectedTimestamp: 100,
		},
		"NoReferenceWithPriority": {
			group:             newGroup(1, nil, 0x02),
			expectedKeyframe:  true,
			expectedTimestamp: 100,
		},
		"NoReferenceWithHighPriority": {
			group:             newGroup(0xFFFF, nil, 0x03),
			expectedKeyframe:  true,
			expectedTimestamp: 100,
		},
		// A single ReferenceBlock makes the block depend on another frame.
		"SingleReference": {
			group:             newGroup(0, []int64{-20}, 0x04),
			expectedKeyframe:  false,
			expectedTimestamp: 100,
		},
		"SingleReferenceWithPriority": {
			group:             newGroup(1, []int64{-20}, 0x05),
			expectedKeyframe:  false,
			expectedTimestamp: 100,
		},
		"SingleForwardReference": {
			group:             newGroup(0, []int64{20}, 0x06),
			expectedKeyframe:  false,
			expectedTimestamp: 100,
		},
		// A self reference (0) marks a frame that cannot be decoded on its own.
		"SelfReferenceZero": {
			group:             newGroup(0, []int64{0}, 0x07),
			expectedKeyframe:  false,
			expectedTimestamp: 100,
		},
		// Multiple references always make the block non-keyframe.
		"MultipleReferences": {
			group:             newGroup(0, []int64{-20, 20}, 0x08),
			expectedKeyframe:  false,
			expectedTimestamp: 100,
		},
		"MultipleReferencesWithPriority": {
			group:             newGroup(2, []int64{-40, -20, 20}, 0x09),
			expectedKeyframe:  false,
			expectedTimestamp: 100,
		},
	}

	for name, testCase := range testCases {
		testCase := testCase
		t.Run(name, func(t *testing.T) {
			input := blockReaderTestHeader{
				Segment: flexSegment{
					Tracks: trackTwoWireTracks(),
					Cluster: []simpleBlockCluster{{
						Timecode:   100,
						BlockGroup: []simpleBlockGroup{testCase.group},
					}},
				},
			}
			r := marshalBlockReaderTestHeader(t, &input)

			rs, err := NewSimpleBlockReader(r)
			if err != nil {
				t.Fatalf("Failed to create BlockReader: '%v'", err)
			}
			defer rs[0].Close()

			b, keyframe, timestamp, err := rs[0].Read()
			if err != nil {
				t.Fatalf("Failed to Read: '%v'", err)
			}
			if keyframe != testCase.expectedKeyframe {
				t.Errorf("Expected keyframe: %v, got: %v", testCase.expectedKeyframe, keyframe)
			}
			if timestamp != testCase.expectedTimestamp {
				t.Errorf("Expected timestamp: %v, got: %v", testCase.expectedTimestamp, timestamp)
			}
			if len(testCase.group.Block[0].Data[0]) != len(b) ||
				!bytes.Equal(testCase.group.Block[0].Data[0], b) {
				t.Errorf("Expected bytes: %v, got: %v", testCase.group.Block[0].Data[0], b)
			}
		})
	}
}

// TestBlockReader_BlockGroupAndSimpleBlockInterleaved verifies that the
// keyframe fix does not disturb frame data, order and timestamps when the
// block types are interleaved across tracks and within a cluster. The
// SimpleBlock keyframe flag is stored in the file and must be preserved.
func TestBlockReader_BlockGroupAndSimpleBlockInterleaved(t *testing.T) {
	input := blockReaderTestHeader{
		Segment: flexSegment{
			Tracks: trackTwoWireTracks(),
			Cluster: []simpleBlockCluster{
				{
					Timecode: 100,
					SimpleBlock: []ebml.Block{
						{
							TrackNumber: 1,
							Timecode:    -10,
							Keyframe:    false,
							Data:        [][]byte{{0x01, 0x02}},
						},
						{
							TrackNumber: 2,
							Timecode:    10,
							Keyframe:    true,
							Data:        [][]byte{{0x03, 0x04, 0x05}},
						},
					},
					BlockGroup: []simpleBlockGroup{
						{
							// Independent BlockGroup frame on track 1.
							Block: []ebml.Block{{
								TrackNumber: 1,
								Timecode:    20,
								Data:        [][]byte{{0x06}},
							}},
						},
						{
							// Dependent BlockGroup frame on track 2, with a
							// non-zero ReferencePriority that must not make it
							// a keyframe.
							Block: []ebml.Block{{
								TrackNumber: 2,
								Timecode:    30,
								Data:        [][]byte{{0x07}},
							}},
							ReferencePriority: 1,
							ReferenceBlock:    []int64{-20},
						},
					},
				},
				{
					Timecode: 200,
					SimpleBlock: []ebml.Block{
						{
							TrackNumber: 2,
							Timecode:    0,
							Keyframe:    false,
							Data:        [][]byte{{0x08}},
						},
						{
							TrackNumber: 1,
							Timecode:    10,
							Keyframe:    true,
							Data:        [][]byte{{0x09}},
						},
					},
					BlockGroup: []simpleBlockGroup{
						{
							// Dependent BlockGroup frame on track 1 with a zero
							// ReferencePriority; the missing ReferenceBlock of
							// the group is what determines the flag, not the
							// priority.
							Block: []ebml.Block{{
								TrackNumber: 1,
								Timecode:    20,
								Data:        [][]byte{{0x0A}},
							}},
						},
					},
				},
			},
		},
	}
	r := marshalBlockReaderTestHeader(t, &input)

	rs, err := NewSimpleBlockReader(r)
	if err != nil {
		t.Fatalf("Failed to create BlockReader: '%v'", err)
	}
	if len(rs) != 2 {
		t.Fatalf("Expected 2 readers, got: %d", len(rs))
	}

	expected := [][]frame{
		{
			{keyframe: false, timestamp: 90, b: []byte{0x01, 0x02}},
			{keyframe: true, timestamp: 120, b: []byte{0x06}},
			{keyframe: true, timestamp: 210, b: []byte{0x09}},
			{keyframe: true, timestamp: 220, b: []byte{0x0A}},
		},
		{
			{keyframe: true, timestamp: 110, b: []byte{0x03, 0x04, 0x05}},
			{keyframe: false, timestamp: 130, b: []byte{0x07}},
			{keyframe: false, timestamp: 200, b: []byte{0x08}},
		},
	}

	var wg sync.WaitGroup
	wg.Add(len(expected))
	for i := range expected {
		i := i
		go func() {
			defer wg.Done()
			for j, d := range expected[i] {
				b, keyframe, timestamp, err := rs[i].Read()
				if err != nil {
					t.Errorf("Track %d frame %d: Failed to Read: '%v'", i+1, j, err)
					return
				}
				if keyframe != d.keyframe {
					t.Errorf("Track %d frame %d: Expected keyframe: %v, got: %v", i+1, j, d.keyframe, keyframe)
				}
				if timestamp != d.timestamp {
					t.Errorf("Track %d frame %d: Expected timestamp: %v, got: %v", i+1, j, d.timestamp, timestamp)
				}
				if !bytes.Equal(b, d.b) {
					t.Errorf("Track %d frame %d: Expected bytes: %v, got: %v", i+1, j, d.b, b)
				}
			}
			if _, _, _, err := rs[i].Read(); err != io.EOF {
				t.Errorf("Track %d: Expected EOF, got: '%v'", i+1, err)
			}
			if err := rs[i].Close(); err != nil {
				t.Errorf("Track %d: Unexpected Close error: '%v'", i+1, err)
			}
		}()
	}
	wg.Wait()
}

// TestBlockReader_InvalidBlockGroupReference verifies that contradictory
// reference information is reported with a locatable error and that the
// stream keeps delivering the surrounding frames.
func TestBlockReader_InvalidBlockGroupReference(t *testing.T) {
	input := blockReaderTestHeader{
		Segment: flexSegment{
			Tracks: trackTwoWireTracks(),
			Cluster: []simpleBlockCluster{{
				Timecode: 100,
				SimpleBlock: []ebml.Block{
					{
						TrackNumber: 2,
						Timecode:    0,
						Keyframe:    true,
						Data:        [][]byte{{0x01}},
					},
				},
				BlockGroup: []simpleBlockGroup{
					{
						// A self-reference may not be combined with other
						// references (RFC 9559 Section 5.1.3.5.5).
						Block: []ebml.Block{{
							TrackNumber: 1,
							Timecode:    10,
							Data:        [][]byte{{0x02}},
						}},
						ReferencePriority: 1,
						ReferenceBlock:    []int64{0, -10},
					},
					{
						Block: []ebml.Block{{
							TrackNumber: 1,
							Timecode:    30,
							Data:        [][]byte{{0x03}},
						}},
						ReferenceBlock: []int64{-20},
					},
				},
			}},
		},
	}
	r := marshalBlockReaderTestHeader(t, &input)

	rs, err := NewSimpleBlockReader(r)
	if err != nil {
		t.Fatalf("Failed to create BlockReader: '%v'", err)
	}
	defer func() {
		for _, r := range rs {
			_ = r.Close()
		}
	}()

	// Frames are delivered through synchronous per-track channels, so both
	// tracks must be consumed concurrently while the affected track reports
	// its error.
	type readOutcome struct {
		b         []byte
		keyframe  bool
		timestamp int64
		err       error
	}
	ch1 := make(chan readOutcome, 2)
	ch2 := make(chan readOutcome, 1)
	go func() {
		for i := 0; i < 2; i++ {
			b, keyframe, timestamp, err := rs[0].Read()
			ch1 <- readOutcome{b: b, keyframe: keyframe, timestamp: timestamp, err: err}
		}
	}()
	go func() {
		b, keyframe, timestamp, err := rs[1].Read()
		ch2 <- readOutcome{b: b, keyframe: keyframe, timestamp: timestamp, err: err}
	}()
	read := func(ch chan readOutcome) readOutcome {
		select {
		case res := <-ch:
			return res
		case <-time.After(2 * time.Second):
			return readOutcome{err: errTimeout}
		}
	}

	// The first read on the affected track reports the locatable error.
	res := read(ch1)
	if !errors.Is(res.err, ErrInvalidBlockGroupReference) {
		t.Fatalf("Expected error: '%v', got: '%v'", ErrInvalidBlockGroupReference, res.err)
	}
	var bgErr *BlockGroupError
	if !errors.As(res.err, &bgErr) {
		t.Fatalf("Expected *BlockGroupError, got: %T", res.err)
	}
	if bgErr.TrackNumber != 1 {
		t.Errorf("Expected track number: 1, got: %d", bgErr.TrackNumber)
	}
	if bgErr.Timestamp != 110 || bgErr.ClusterTimecode != 100 || bgErr.BlockTimecode != 10 {
		t.Errorf("Unexpected error location: %+v", bgErr)
	}
	if len(bgErr.ReferenceBlocks) != 2 || bgErr.ReferenceBlocks[0] != 0 || bgErr.ReferenceBlocks[1] != -10 {
		t.Errorf("Unexpected references: %v", bgErr.ReferenceBlocks)
	}

	// The following valid BlockGroup frame is still delivered.
	res = read(ch1)
	if res.err != nil {
		t.Fatalf("Failed to Read: '%v'", res.err)
	}
	if res.keyframe {
		t.Error("Expected dependent BlockGroup frame to be a non-keyframe")
	}
	if res.timestamp != 130 || !bytes.Equal(res.b, []byte{0x03}) {
		t.Errorf("Unexpected frame: %+v", res)
	}

	// The other track is unaffected.
	res = read(ch2)
	if res.err != nil {
		t.Fatalf("Failed to Read: '%v'", res.err)
	}
	if !res.keyframe || res.timestamp != 100 || !bytes.Equal(res.b, []byte{0x01}) {
		t.Errorf("Unexpected frame: %+v", res)
	}
}
