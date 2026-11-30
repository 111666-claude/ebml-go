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
							Timecode: uint64(30),
							PrevSize: uint64(39),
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

func TestBlockReader_DiscardPadding(t *testing.T) {
	type testMkvHeader struct {
		Segment flexSegment `ebml:"Segment"`
	}
	intVal := func(v int64) *int64 { return &v }

	type expectedFrame struct {
		keyframe       bool
		timestamp      int64
		b              []byte
		discardPadding *int64
	}

	input := testMkvHeader{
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
							Data:        [][]byte{{0x01, 0x02}},
						},
					},
					BlockGroup: []simpleBlockGroup{
						{ // Positive DiscardPadding on track 1
							Block: []ebml.Block{
								{
									TrackNumber: 1,
									Timecode:    int16(10),
									Data:        [][]byte{{0x03}},
								},
							},
							DiscardPadding: intVal(300),
						},
						{ // Negative DiscardPadding on track 2
							Block: []ebml.Block{
								{
									TrackNumber: 2,
									Timecode:    int16(20),
									Data:        [][]byte{{0x04, 0x05}},
								},
							},
							DiscardPadding: intVal(-150),
						},
						{ // Laced block on track 2, padding applies to all frames of the block
							Block: []ebml.Block{
								{
									TrackNumber: 2,
									Timecode:    int16(30),
									Lacing:      ebml.LacingXiph,
									Data:        [][]byte{{0x06}, {0x07, 0x08}},
								},
							},
							DiscardPadding: intVal(42),
						},
						{ // No DiscardPadding on track 1
							Block: []ebml.Block{
								{
									TrackNumber: 1,
									Timecode:    int16(40),
									Data:        [][]byte{{0x09}},
								},
							},
						},
					},
				},
			},
		},
	}
	expected := [][]expectedFrame{
		{
			{keyframe: false, timestamp: 90, b: []byte{0x01, 0x02}, discardPadding: nil},
			{keyframe: false, timestamp: 110, b: []byte{0x03}, discardPadding: intVal(300)},
			{keyframe: false, timestamp: 140, b: []byte{0x09}, discardPadding: nil},
		},
		{
			{keyframe: false, timestamp: 120, b: []byte{0x04, 0x05}, discardPadding: intVal(-150)},
			{keyframe: false, timestamp: 130, b: []byte{0x06}, discardPadding: intVal(42)},
			{keyframe: false, timestamp: 130, b: []byte{0x07, 0x08}, discardPadding: intVal(42)},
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
	if len(rs) != len(expected) {
		t.Fatalf("Number of the returned reader (%d) must be same as the number of TrackEntry (%d)", len(rs), len(expected))
	}

	var wg sync.WaitGroup
	wg.Add(len(expected))
	for i, dd := range expected {
		i, dd := i, dd
		go func() {
			defer wg.Done()

			r, ok := rs[i].(BlockReadCloserWithDiscardPadding)
			if !ok {
				t.Errorf("Reader[%d] doesn't implement BlockReadCloserWithDiscardPadding", i)
				return
			}
			for j, d := range dd {
				var buf []byte
				var keyframe bool
				var timestamp int64
				var discardPadding *int64
				var checkPadding bool
				var err error
				if j == 0 {
					// The original Read interface must keep working on the same reader.
					buf, keyframe, timestamp, err = r.Read()
				} else {
					buf, keyframe, timestamp, discardPadding, err = r.ReadWithDiscardPadding()
					checkPadding = true
				}
				if err != nil {
					t.Errorf("Failed to Read: '%v'", err)
					return
				}
				if keyframe != d.keyframe {
					t.Errorf("Frame[%d][%d]: expected keyframe: %v, got: %v", i, j, d.keyframe, keyframe)
				}
				if timestamp != d.timestamp {
					t.Errorf("Frame[%d][%d]: expected timestamp: %v, got: %v", i, j, d.timestamp, timestamp)
				}
				if !bytes.Equal(buf, d.b) {
					t.Errorf("Frame[%d][%d]: expected bytes: %v, got: %v", i, j, d.b, buf)
				}
				if checkPadding && !reflect.DeepEqual(discardPadding, d.discardPadding) {
					t.Errorf("Frame[%d][%d]: expected discardPadding: %v, got: %v",
						i, j, d.discardPadding, discardPadding)
				}
			}
			if _, _, _, _, err := r.ReadWithDiscardPadding(); err != io.EOF {
				t.Errorf("Expected: EOF, got: %v", err)
			}
			if err := r.Close(); err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
		}()
	}
	wg.Wait()
}

func TestBlockReader_CorruptedDiscardPadding(t *testing.T) {
	testBinary := []byte{
		0x18, 0x53, 0x80, 0x67, 0xFF, // Segment
		0x16, 0x54, 0xae, 0x6b, 0x85, // Tracks
		0xae, 0x83, // TrackEntry[0]
		0xd7, 0x81, 0x01, // TrackNumber=1
		0x1F, 0x43, 0xB6, 0x75, 0xFF, // Cluster
		0xE7, 0x81, 0x00, // Timecode
		0xA0, 0x92, // BlockGroup
		0xA1, 0x84, 0x81, 0x00, 0x00, 0x00, // Block
		0x75, 0xA2, 0x89, // DiscardPadding with invalid size (9 bytes for Int)
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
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
		t.Fatalf("Number of the returned reader (%d) must be same as the number of TrackEntry (%d)", len(rs), 1)
	}

	go func() {
		if err := readWithTimeout(rs[0]); err != io.EOF {
			t.Errorf("Unexpected Read error: '%v'", err)
		}
		close(chFatal)
	}()

	select {
	case err := <-chFatal:
		if !errors.Is(err, ebml.ErrInvalidElementSize) {
			t.Errorf("Expected error: '%v', got: '%v'", ebml.ErrInvalidElementSize, err)
		}
	case <-time.After(time.Second):
		t.Error("Timeout")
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
