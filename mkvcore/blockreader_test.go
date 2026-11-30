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
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/at-wat/ebml-go"
	"github.com/at-wat/ebml-go/internal/buffercloser"
)

func TestBlockReader(t *testing.T) {
	type testMkvHeader struct {
		Segment flexSegment `ebml:"Segment"`
	}
	testCases := map[string]struct {
		input                testMkvHeader
		expectedTrackEntries []TrackEntry
		expected             [][]frame
	}{
		"TwoTracks": {
			input: testMkvHeader{
				Segment: flexSegment{
					Tracks: flexTracks{TrackEntry: []interface{}{
						map[string]interface{}{"TrackNumber": uint(1)},
						map[string]interface{}{"TrackNumber": uint(2)},
					}},
					Cluster: []simpleBlockCluster{
						{
							Timecode: uint64(100),
							SimpleBlock: []ebml.Block{
								{
									TrackNumber: 1,
									Timecode:    int16(-10),
									Keyframe:    false,
									Data:        [][]byte{{0x01, 0x02}},
								},
								{
									TrackNumber: 2,
									Timecode:    int16(10),
									Keyframe:    true,
									Data:        [][]byte{{0x03, 0x04, 0x05}},
								},
								{
									TrackNumber: 1,
									Timecode:    int16(30),
									Keyframe:    true,
									Data:        [][]byte{{0x06}},
								},
							},
						},
						{
							Timecode: uint64(130),
							SimpleBlock: []ebml.Block{
								{
									TrackNumber: 1,
									Timecode:    int16(10),
									Keyframe:    true,
									Data:        [][]byte{{0x07, 0x08}},
								},
								{
									TrackNumber: 2,
									Timecode:    int16(20),
									Keyframe:    false,
									Data:        [][]byte{{0x09}},
								},
							},
						},
						{
							Timecode: uint64(150),
						},
					},
				},
			},
			expectedTrackEntries: []TrackEntry{
				{TrackNumber: 1},
				{TrackNumber: 2},
			},
			expected: [][]frame{
				{
					{keyframe: false, timestamp: 90, b: []byte{0x01, 0x02}},
					{keyframe: true, timestamp: 130, b: []byte{0x06}},
					{keyframe: true, timestamp: 140, b: []byte{0x07, 0x08}},
				},
				{
					{keyframe: true, timestamp: 110, b: []byte{0x03, 0x04, 0x05}},
					{keyframe: false, timestamp: 150, b: []byte{0x09}},
				},
			},
		},
		"SimpleBlockAndBlock": {
			input: testMkvHeader{
				Segment: flexSegment{
					Tracks: flexTracks{TrackEntry: []interface{}{
						map[string]interface{}{"TrackNumber": uint(1)},
						map[string]interface{}{"TrackNumber": uint(2)},
					}},
					Cluster: []simpleBlockCluster{
						{
							Timecode: uint64(100),
							SimpleBlock: []ebml.Block{
								{
									TrackNumber: 1,
									Timecode:    int16(-10),
									Keyframe:    false,
									Data:        [][]byte{{0x01, 0x02}},
								},
								{
									TrackNumber: 2,
									Timecode:    int16(10),
									Keyframe:    true,
									Data:        [][]byte{{0x03, 0x04, 0x05}},
								},
							},
							BlockGroup: []simpleBlockGroup{
								{
									Block: []ebml.Block{
										{
											TrackNumber: 1,
											Timecode:    int16(30),
											Data:        [][]byte{{0x06}},
										},
									},
									ReferencePriority: 1,
								},
								{
									Block: []ebml.Block{
										{
											TrackNumber: 2,
											Timecode:    int16(40),
											Data:        [][]byte{{0x07}},
										},
									},
								},
							},
						},
					},
				},
			},
			expectedTrackEntries: []TrackEntry{
				{TrackNumber: 1},
				{TrackNumber: 2},
			},
			expected: [][]frame{
				{
					{keyframe: false, timestamp: 90, b: []byte{0x01, 0x02}},
					{keyframe: true, timestamp: 130, b: []byte{0x06}},
				},
				{
					{keyframe: true, timestamp: 110, b: []byte{0x03, 0x04, 0x05}},
					{keyframe: false, timestamp: 140, b: []byte{0x07}},
				},
			},
		},
		"NoBlock": {
			input: testMkvHeader{
				Segment: flexSegment{
					Tracks: flexTracks{TrackEntry: []interface{}{
						map[string]interface{}{"TrackNumber": uint(1)},
						map[string]interface{}{"TrackNumber": uint(2)},
					}},
					Cluster: []simpleBlockCluster{},
				},
			},
			expectedTrackEntries: []TrackEntry{
				{TrackNumber: 1},
				{TrackNumber: 2},
			},
			expected: [][]frame{{}, {}},
		},
		"NoCluster": {
			input: testMkvHeader{
				Segment: flexSegment{
					Tracks: flexTracks{TrackEntry: []interface{}{
						map[string]interface{}{"TrackNumber": uint(1)},
						map[string]interface{}{"TrackNumber": uint(2)},
					}},
				},
			},
			expectedTrackEntries: []TrackEntry{
				{TrackNumber: 1},
				{TrackNumber: 2},
			},
			expected: [][]frame{{}, {}},
		},
	}

	for name, testCase := range testCases {
		testCase := testCase
		t.Run(name, func(t *testing.T) {
			buf := buffercloser.New()
			if err := ebml.Marshal(&testCase.input, buf); err != nil {
				t.Fatalf("Failed to marshal test data: '%v'", err)
			}
			buf.Close()

			rs, err := NewSimpleBlockReader(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("Failed to create BlockReader: '%v'", err)
			}

			if len(rs) != len(testCase.expected) {
				t.Fatalf("Number of the returned writer (%d) must be same as the number of TrackEntry (%d)", len(rs), len(testCase.expected))
			}

			for i, r := range rs {
				if !reflect.DeepEqual(testCase.expectedTrackEntries[i], r.TrackEntry()) {
					t.Errorf("Expected TrackEntry[%d]: %v, got: %v", i, testCase.expectedTrackEntries[i], r.TrackEntry())
				}
			}

			var wg sync.WaitGroup
			wg.Add(len(testCase.expected))

			for i, dd := range testCase.expected {
				i, dd := i, dd
				go func() {
					defer wg.Done()

					for _, d := range dd {
						buf, keyframe, timestamp, err := rs[i].Read()
						if err != nil {
							t.Errorf("Failed to Read: '%v'", err)
						}
						if keyframe != d.keyframe {
							t.Errorf("Expected keyframe: %v, got: %v", d.keyframe, keyframe)
						}
						if timestamp != d.timestamp {
							t.Errorf("Expected timestamp: %v, got: %v", d.timestamp, timestamp)
						}
						if !bytes.Equal(buf, d.b) {
							t.Errorf("Expected bytes: %v, got: %v", d.b, buf)
						}
					}
					if _, _, _, err := rs[i].Read(); err != io.EOF {
						t.Errorf("Expected: EOF, got: %v", err)
					}
					if err := rs[i].Close(); err != nil {
						t.Errorf("Unexpected error: %v", err)
					}
				}()
			}

			wg.Wait()
		})
	}
}

var errTimeout = errors.New("timeout")

func readWithTimeout(r BlockReader) error {
	errCh := make(chan error)
	go func() {
		_, _, _, err := r.Read()
		errCh <- err
	}()

	select {
	case err := <-errCh:
		return err
	case <-time.After(time.Second):
		return errTimeout
	}
}

func TestBlockReader_Close(t *testing.T) {
	type testMkvHeader struct {
		Segment flexSegment `ebml:"Segment"`
	}
	input := testMkvHeader{
		Segment: flexSegment{
			Tracks: flexTracks{TrackEntry: []interface{}{
				map[string]interface{}{"TrackNumber": uint(1)},
				map[string]interface{}{"TrackNumber": uint(2)},
			}},
			Cluster: []simpleBlockCluster{
				{
					SimpleBlock: []ebml.Block{
						{TrackNumber: 1, Data: [][]byte{{0x01}}},
						{TrackNumber: 2, Data: [][]byte{{0x02}}},
						{TrackNumber: 1, Data: [][]byte{{0x03}}},
					},
				},
			},
		},
	}

	buf := buffercloser.New()
	if err := ebml.Marshal(&input, buf); err != nil {
		t.Fatalf("Failed to marshal test data: '%v'", err)
	}
	buf.Close()

	rs, err := NewSimpleBlockReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("Failed to create BlockReader: '%v'", err)
	}

	if len(rs) != 2 {
		t.Fatalf("Number of the returned writer (%d) must be same as the number of TrackEntry (%d)", len(rs), 2)
	}

	if err := rs[0].Close(); err != nil {
		t.Fatalf("Unexpected Close error: '%v'", err)
	}

	if err := readWithTimeout(rs[1]); err != nil {
		t.Fatalf("Unexpected Read error: '%v'", err)
	}
}

func TestBlockReader_FailingOptions(t *testing.T) {
	errDummy0 := errors.New("an error 0")
	errDummy1 := errors.New("an error 1")

	cases := map[string]struct {
		opts []BlockReaderOption
		err  error
	}{
		"ReaderOptionError": {
			opts: []BlockReaderOption{
				BlockReaderOptionFn(func(*BlockReaderOptions) error { return errDummy0 }),
			},
			err: errDummy0,
		},
		"UnmarshalOptionError": {
			opts: []BlockReaderOption{
				WithUnmarshalOptions(
					func(*ebml.UnmarshalOptions) error { return errDummy1 },
				),
			},
			err: errDummy1,
		},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			buf := bytes.NewReader([]byte{})
			_, err := NewSimpleBlockReader(buf, c.opts...)
			if !errors.Is(err, c.err) {
				t.Errorf("Expected error: '%v', got: '%v'", c.err, err)
			}
		})
	}
}

func TestBlockReader_WithUnmarshalOptions(t *testing.T) {
	testCases := map[string]struct {
		opts     []BlockReaderOption
		err      error
		nReaders int
	}{
		"Default": {
			err: ebml.ErrUnknownElement,
		},
		"IgnoreUnknown": {
			opts: []BlockReaderOption{
				WithUnmarshalOptions(ebml.WithIgnoreUnknown(true)),
			},
			nReaders: 1,
		},
	}

	for name, testCase := range testCases {
		testCase := testCase
		t.Run(name, func(t *testing.T) {
			testBinary := []byte{
				0x18, 0x53, 0x80, 0x67, 0xFF, // Segment
				0x16, 0x54, 0xae, 0x6b, 0x87, // Tracks
				0x81, 0x81, // 0x81 is not defined in Matroska v4
				0xae, 0x83, // TrackEntry[0]
				0xd7, 0x81, 0x01, // TrackNumber=1
				0x1F, 0x43, 0xB6, 0x75, 0xFF, // Cluster
				0xE7, 0x81, 0x00, // Timecode
				0xA3, 0x86, 0x81, 0x00, 0x00, 0x88, 0xAA, 0xCC, // SimpleBlock
			}

			rs, err := NewSimpleBlockReader(
				bytes.NewReader(testBinary),
				testCase.opts...,
			)
			if !errors.Is(err, testCase.err) {
				if testCase.err != nil {
					t.Fatalf("Expected error: '%v', got: '%v'", testCase.err, err)
				} else {
					t.Fatalf("Unexpected error: '%v'", err)
				}
			}

			if len(rs) != testCase.nReaders {
				t.Fatalf("Number of the returned writer (%d) must be same as the number of TrackEntry (%d)", len(rs), testCase.nReaders)
			}
		})
	}
}

func TestBlockReader_WithOnFatalHandler(t *testing.T) {
	testBinary := []byte{
		0x18, 0x53, 0x80, 0x67, 0xFF, // Segment
		0x16, 0x54, 0xae, 0x6b, 0x85, // Tracks
		0xae, 0x83, // TrackEntry[0]
		0xd7, 0x81, 0x01, // TrackNumber=1
		0x1F, 0x43, 0xB6, 0x75, 0xFF, // Cluster
		0x81,             // 0x81 is not defined in Matroska v4
		0xE7, 0x81, 0x00, // Timecode
	}

	chFatal := make(chan error)
	rs, err := NewSimpleBlockReader(
		bytes.NewReader(testBinary),
		WithOnFatalHandler(func(err error) {
			chFatal <- err
		}),
	)
	if err != nil {
		t.Fatalf("Unexpected error: '%v'", err)
	}

	if len(rs) != 1 {
		t.Fatalf("Number of the returned writer (%d) must be same as the number of TrackEntry (%d)", len(rs), 1)
	}

	go func() {
		if err := readWithTimeout(rs[0]); err != io.EOF {
			t.Errorf("Unexpected Read error: '%v'", err)
		}
		close(chFatal)
	}()

	select {
	case err := <-chFatal:
		// Expected error
		if !errors.Is(err, ebml.ErrUnknownElement) {
			t.Errorf("Expected error: '%v', got: '%v'", ebml.ErrUnknownElement, err)
		}
	case <-time.After(time.Second):
		t.Error("Timeout")
	}
}

// TestBlockReader_LacingTimestamp verifies that frames inside a laced block
// get per-frame timestamps derived from the track DefaultDuration and the
// Segment TimecodeScale, instead of all frames sharing the block timestamp.
func TestBlockReader_LacingTimestamp(t *testing.T) {
	type testMkvHeader struct {
		Segment flexSegment `ebml:"Segment"`
	}
	testCases := map[string]struct {
		timecodeScale        uint64
		trackEntries         []interface{}
		clusters             []simpleBlockCluster
		expectedTrackEntries []TrackEntry
		expected             [][]frame
	}{
		"ThreeFrameLacingAndInterleavedTrack": {
			// Default TimecodeScale (1 tick = 1 ms), 40 ms per frame.
			timecodeScale: 1000000,
			trackEntries: []interface{}{
				map[string]interface{}{"TrackNumber": uint(1), "DefaultDuration": uint64(40000000)},
				map[string]interface{}{"TrackNumber": uint(2), "DefaultDuration": uint64(20000000)},
			},
			clusters: []simpleBlockCluster{
				{
					Timecode: uint64(100),
					SimpleBlock: []ebml.Block{
						{
							// Three Xiph-laced frames at 100, 140, 180 ms.
							TrackNumber: 1,
							Timecode:    int16(0),
							Keyframe:    true,
							Lacing:      ebml.LacingXiph,
							Data:        [][]byte{{0x01}, {0x02}, {0x03}},
						},
						{
							// Interleaved single frame of the other track.
							TrackNumber: 2,
							Timecode:    int16(10),
							Keyframe:    true,
							Data:        [][]byte{{0x11}},
						},
						{
							// Three EBML-laced frames including a negative
							// relative block timecode: 90, 130, 170 ms.
							TrackNumber: 1,
							Timecode:    int16(-10),
							Lacing:      ebml.LacingEBML,
							Data:        [][]byte{{0x04}, {0x05}, {0x06}},
						},
					},
				},
				{
					// Cross-cluster laced block: 300, 340, 380 ms.
					Timecode: uint64(300),
					SimpleBlock: []ebml.Block{
						{
							TrackNumber: 1,
							Timecode:    int16(0),
							Keyframe:    true,
							Lacing:      ebml.LacingFixed,
							Data:        [][]byte{{0x07}, {0x08}, {0x09}},
						},
					},
				},
			},
			expectedTrackEntries: []TrackEntry{
				{TrackNumber: 1, DefaultDuration: 40000000},
				{TrackNumber: 2, DefaultDuration: 20000000},
			},
			expected: [][]frame{
				{
					{keyframe: true, timestamp: 100, b: []byte{0x01}},
					{keyframe: true, timestamp: 140, b: []byte{0x02}},
					{keyframe: true, timestamp: 180, b: []byte{0x03}},
					{keyframe: false, timestamp: 90, b: []byte{0x04}},
					{keyframe: false, timestamp: 130, b: []byte{0x05}},
					{keyframe: false, timestamp: 170, b: []byte{0x06}},
					{keyframe: true, timestamp: 300, b: []byte{0x07}},
					{keyframe: true, timestamp: 340, b: []byte{0x08}},
					{keyframe: true, timestamp: 380, b: []byte{0x09}},
				},
				{
					{keyframe: true, timestamp: 110, b: []byte{0x11}},
				},
			},
		},
		"NonDivisibleRounding": {
			// 2 ms ticks; DefaultDuration 10,000,000 ns = 5 ticks per frame,
			// while 7,000,000 ns = 3.5 ticks must round half-up per frame
			// without accumulating across blocks.
			timecodeScale: 2000000,
			trackEntries: []interface{}{
				map[string]interface{}{"TrackNumber": uint(1), "DefaultDuration": uint64(7000000)},
				map[string]interface{}{"TrackNumber": uint(2), "DefaultDuration": uint64(10000000)},
			},
			clusters: []simpleBlockCluster{
				{
					Timecode: uint64(10),
					SimpleBlock: []ebml.Block{
						{
							// Block at tick 10: 10, round(13.5)=14,
							// round(17)=17.
							TrackNumber: 1,
							Timecode:    int16(0),
							Keyframe:    true,
							Lacing:      ebml.LacingXiph,
							Data:        [][]byte{{0x01}, {0x02}, {0x03}},
						},
						{
							// Other track: 20, 25, 30 ticks.
							TrackNumber: 2,
							Timecode:    int16(10),
							Keyframe:    true,
							Lacing:      ebml.LacingXiph,
							Data:        [][]byte{{0x11}, {0x12}, {0x13}},
						},
						{
							// A second block on track 1 restarts the rounding
							// from its own base: 30, 34, 37.
							TrackNumber: 1,
							Timecode:    int16(20),
							Keyframe:    true,
							Lacing:      ebml.LacingXiph,
							Data:        [][]byte{{0x04}, {0x05}, {0x06}},
						},
					},
				},
			},
			expectedTrackEntries: []TrackEntry{
				{TrackNumber: 1, DefaultDuration: 7000000},
				{TrackNumber: 2, DefaultDuration: 10000000},
			},
			expected: [][]frame{
				{
					{keyframe: true, timestamp: 10, b: []byte{0x01}},
					{keyframe: true, timestamp: 14, b: []byte{0x02}},
					{keyframe: true, timestamp: 17, b: []byte{0x03}},
					{keyframe: true, timestamp: 30, b: []byte{0x04}},
					{keyframe: true, timestamp: 34, b: []byte{0x05}},
					{keyframe: true, timestamp: 37, b: []byte{0x06}},
				},
				{
					{keyframe: true, timestamp: 20, b: []byte{0x11}},
					{keyframe: true, timestamp: 25, b: []byte{0x12}},
					{keyframe: true, timestamp: 30, b: []byte{0x13}},
				},
			},
		},
		"NonDefaultTimecodeScale": {
			// 100 us ticks (TimecodeScale = 100,000 ns);
			// DefaultDuration 250,000 ns = 2.5 ticks per frame.
			timecodeScale: 100000,
			trackEntries: []interface{}{
				map[string]interface{}{"TrackNumber": uint(1), "DefaultDuration": uint64(250000)},
			},
			clusters: []simpleBlockCluster{
				{
					Timecode: uint64(1000),
					SimpleBlock: []ebml.Block{
						{
							// 1000, round(1002.5)=1003, round(1005)=1005.
							TrackNumber: 1,
							Timecode:    int16(0),
							Keyframe:    true,
							Lacing:      ebml.LacingXiph,
							Data:        [][]byte{{0x01}, {0x02}, {0x03}},
						},
					},
				},
				{
					// Cross-cluster block restarts from its own base.
					Timecode: uint64(2000),
					SimpleBlock: []ebml.Block{
						{
							TrackNumber: 1,
							Timecode:    int16(-50),
							Keyframe:    true,
							Lacing:      ebml.LacingXiph,
							Data:        [][]byte{{0x04}, {0x05}, {0x06}},
						},
					},
				},
			},
			expectedTrackEntries: []TrackEntry{
				{TrackNumber: 1, DefaultDuration: 250000},
			},
			expected: [][]frame{
				{
					{keyframe: true, timestamp: 1000, b: []byte{0x01}},
					{keyframe: true, timestamp: 1003, b: []byte{0x02}},
					{keyframe: true, timestamp: 1005, b: []byte{0x03}},
					{keyframe: true, timestamp: 1950, b: []byte{0x04}},
					{keyframe: true, timestamp: 1953, b: []byte{0x05}},
					{keyframe: true, timestamp: 1955, b: []byte{0x06}},
				},
			},
		},
		"NoDefaultDuration": {
			// Without DefaultDuration, every lace keeps the block timestamp,
			// matching the legacy behavior for single-frame blocks.
			timecodeScale: 1000000,
			trackEntries: []interface{}{
				map[string]interface{}{"TrackNumber": uint(1)},
			},
			clusters: []simpleBlockCluster{
				{
					Timecode: uint64(100),
					SimpleBlock: []ebml.Block{
						{
							TrackNumber: 1,
							Timecode:    int16(-10),
							Keyframe:    true,
							Lacing:      ebml.LacingXiph,
							Data:        [][]byte{{0x01}, {0x02}, {0x03}},
						},
						{
							TrackNumber: 1,
							Timecode:    int16(30),
							Data:        [][]byte{{0x04}},
						},
					},
				},
			},
			expectedTrackEntries: []TrackEntry{
				{TrackNumber: 1},
			},
			expected: [][]frame{
				{
					{keyframe: true, timestamp: 90, b: []byte{0x01}},
					{keyframe: true, timestamp: 90, b: []byte{0x02}},
					{keyframe: true, timestamp: 90, b: []byte{0x03}},
					{keyframe: false, timestamp: 130, b: []byte{0x04}},
				},
			},
		},
	}

	for name, testCase := range testCases {
		testCase := testCase
		t.Run(name, func(t *testing.T) {
			input := testMkvHeader{
				Segment: flexSegment{
					Info: map[string]interface{}{
						"TimecodeScale": testCase.timecodeScale,
					},
					Tracks:  flexTracks{TrackEntry: testCase.trackEntries},
					Cluster: testCase.clusters,
				},
			}

			buf := buffercloser.New()
			if err := ebml.Marshal(&input, buf); err != nil {
				t.Fatalf("Failed to marshal test data: '%v'", err)
			}
			buf.Close()

			rs, err := NewSimpleBlockReader(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("Failed to create BlockReader: '%v'", err)
			}

			if len(rs) != len(testCase.expected) {
				t.Fatalf("Number of the returned reader (%d) must be same as the number of TrackEntry (%d)",
					len(rs), len(testCase.expected))
			}

			for i, r := range rs {
				if !reflect.DeepEqual(testCase.expectedTrackEntries[i], r.TrackEntry()) {
					t.Errorf("Expected TrackEntry[%d]: %v, got: %v",
						i, testCase.expectedTrackEntries[i], r.TrackEntry())
				}
			}

			var wg sync.WaitGroup
			wg.Add(len(testCase.expected))

			for i, dd := range testCase.expected {
				i, dd := i, dd
				go func() {
					defer wg.Done()

					for _, d := range dd {
						b, keyframe, timestamp, err := rs[i].Read()
						if err != nil {
							t.Errorf("Failed to Read: '%v'", err)
						}
						if keyframe != d.keyframe {
							t.Errorf("Expected keyframe: %v, got: %v", d.keyframe, keyframe)
						}
						if timestamp != d.timestamp {
							t.Errorf("Expected timestamp: %v, got: %v", d.timestamp, timestamp)
						}
						if !bytes.Equal(b, d.b) {
							t.Errorf("Expected bytes: %v, got: %v", d.b, b)
						}
					}
					if _, _, _, err := rs[i].Read(); err != io.EOF {
						t.Errorf("Expected: EOF, got: %v", err)
					}
					if err := rs[i].Close(); err != nil {
						t.Errorf("Unexpected error: %v", err)
					}
				}()
			}

			wg.Wait()
		})
	}
}
