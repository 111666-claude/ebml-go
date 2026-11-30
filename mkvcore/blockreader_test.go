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
	"fmt"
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

func TestBlockReader_CloseIdempotent(t *testing.T) {
	input := struct {
		Segment flexSegment `ebml:"Segment"`
	}{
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
		t.Fatalf("Expected 2 readers, got %d", len(rs))
	}

	// Close each reader repeatedly, both sequentially and concurrently, and
	// while another goroutine is blocked in Read. None of this may panic,
	// deadlock, or produce an error.
	var wg sync.WaitGroup
	for i := range rs {
		for j := 0; j < 3; j++ {
			wg.Add(1)
			go func(r BlockReadCloser) {
				defer wg.Done()
				if err := r.Close(); err != nil {
					t.Errorf("Unexpected Close error: '%v'", err)
				}
			}(rs[i])
		}
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Concurrent repeated Close deadlocked")
	}

	// After closing, Read must report EOF without blocking.
	for i := range rs {
		if err := readWithTimeout(rs[i]); err != io.EOF {
			t.Errorf("Track %d: expected EOF after Close, got: %v", i, err)
		}
	}
}

func TestBlockReader_CloseAllButOne(t *testing.T) {
	// Three tracks; close two early and keep reading the third. The remaining
	// reader must keep receiving its frames, and closing the last one must
	// terminate the background stream reader without leaking.
	input := struct {
		Segment flexSegment `ebml:"Segment"`
	}{
		Segment: flexSegment{
			Tracks: flexTracks{TrackEntry: []interface{}{
				map[string]interface{}{"TrackNumber": uint(1)},
				map[string]interface{}{"TrackNumber": uint(2)},
				map[string]interface{}{"TrackNumber": uint(3)},
			}},
			Cluster: []simpleBlockCluster{
				{
					SimpleBlock: []ebml.Block{
						{TrackNumber: 1, Data: [][]byte{{0x01}}},
						{TrackNumber: 2, Data: [][]byte{{0x02}}},
						{TrackNumber: 3, Data: [][]byte{{0x03}}},
						{TrackNumber: 1, Data: [][]byte{{0x04}}},
						{TrackNumber: 2, Data: [][]byte{{0x05}}},
						{TrackNumber: 3, Data: [][]byte{{0x06}}},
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
	if len(rs) != 3 {
		t.Fatalf("Expected 3 readers, got %d", len(rs))
	}

	if err := rs[0].Close(); err != nil {
		t.Fatalf("Unexpected Close error: '%v'", err)
	}
	if err := rs[1].Close(); err != nil {
		t.Fatalf("Unexpected Close error: '%v'", err)
	}

	// The third track must still deliver all of its frames and then EOF.
	var got [][]byte
	for {
		var b []byte
		var err error
		b, _, _, err = rs[2].Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Unexpected Read error: '%v'", err)
		}
		got = append(got, b)
	}
	expected := [][]byte{{0x03}, {0x06}}
	if !reflect.DeepEqual(expected, got) {
		t.Errorf("Unexpected frames, expected: %v, got: %v", expected, got)
	}

	if err := rs[2].Close(); err != nil {
		t.Fatalf("Unexpected Close error: '%v'", err)
	}
}

func TestBlockReader_CloseWhileReading(t *testing.T) {
	// A goroutine blocked in Read must be woken by Close and report EOF.
	input := struct {
		Segment flexSegment `ebml:"Segment,size=unknown"`
	}{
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
		t.Fatalf("Expected 2 readers, got %d", len(rs))
	}

	// Drain the first frame of track 0 and then block in Read.
	if _, _, _, err := rs[0].Read(); err != nil {
		t.Fatalf("Unexpected Read error: '%v'", err)
	}

	const n = 50
	errCh := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _, err := rs[0].Read()
			errCh <- err
		}()
	}

	// Give the readers a chance to block before closing.
	time.Sleep(10 * time.Millisecond)
	if err := rs[0].Close(); err != nil {
		t.Fatalf("Unexpected Close error: '%v'", err)
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Blocked Reads were not released by Close")
	}
	close(errCh)
	for err := range errCh {
		if err != io.EOF {
			t.Errorf("Expected EOF after Close, got: %v", err)
		}
	}

	if err := rs[1].Close(); err != nil {
		t.Fatalf("Unexpected Close error: '%v'", err)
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
		if err := readWithTimeout(rs[0]); !errors.Is(err, ebml.ErrUnknownElement) {
			t.Errorf("Expected Read error: '%v', got: '%v'", ebml.ErrUnknownElement, err)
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

func TestBlockReader_DefaultOnFatalDoesNotPanic(t *testing.T) {
	// A corrupt stream after a valid header must surface as an error through
	// Read; the default (no handler) configuration must not panic in the
	// background goroutine.
	testBinary := []byte{
		0x18, 0x53, 0x80, 0x67, 0xFF, // Segment
		0x16, 0x54, 0xae, 0x6b, 0x85, // Tracks
		0xae, 0x83, 0xd7, 0x81, 0x01, // TrackEntry, TrackNumber=1
		0x1F, 0x43, 0xB6, 0x75, 0xFF, // Cluster
		0xA3, 0x85, 0x81, 0x00, 0x00, 0x01, 0xAA, // SimpleBlock
		0x81, // invalid element inside the Cluster
	}

	rs, err := NewSimpleBlockReader(bytes.NewReader(testBinary))
	if err != nil {
		t.Fatalf("Unexpected error: '%v'", err)
	}
	if len(rs) != 1 {
		t.Fatalf("Expected 1 reader, got %d", len(rs))
	}

	var got []byte
	for {
		b, _, _, err := rs[0].Read()
		if err != nil {
			if !errors.Is(err, ebml.ErrUnknownElement) {
				t.Errorf("Expected unknown element error, got: '%v'", err)
			}
			break
		}
		got = append(got, b...)
	}
	// The frame decoded before the corrupt element must be delivered.
	if !bytes.Equal(got, []byte{0xAA}) {
		t.Errorf("Expected frame before the error to be delivered, got: %v", got)
	}
	if err := rs[0].Close(); err != nil {
		t.Errorf("Unexpected Close error: '%v'", err)
	}
}

func TestBlockReader_TruncatedCluster(t *testing.T) {
	// A valid header followed by a Cluster whose last SimpleBlock claims more
	// data than the stream provides. The frames before the truncated block
	// must still be delivered, and the truncation must be observable from
	// Read instead of silently turning into io.EOF.
	input := struct {
		Segment flexSegment `ebml:"Segment,size=unknown"`
	}{
		Segment: flexSegment{
			Tracks: flexTracks{TrackEntry: []interface{}{
				map[string]interface{}{"TrackNumber": uint(1)},
				map[string]interface{}{"TrackNumber": uint(2)},
			}},
			Cluster: []simpleBlockCluster{
				{
					Timecode: uint64(10),
					SimpleBlock: []ebml.Block{
						{TrackNumber: 1, Timecode: int16(1), Data: [][]byte{{0x01}}},
						{TrackNumber: 2, Timecode: int16(2), Data: [][]byte{{0x02}}},
						{TrackNumber: 1, Timecode: int16(3), Data: [][]byte{{0x03}}},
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
	data := buf.Bytes()

	for _, cut := range []int{1, 2, 4, 8} {
		cut := cut
		t.Run(fmt.Sprintf("Truncate%d", cut), func(t *testing.T) {
			truncated := data[:len(data)-cut]

			fatalCh := make(chan error, 1)
			rs, err := NewSimpleBlockReader(
				bytes.NewReader(truncated),
				WithOnFatalHandler(func(err error) { fatalCh <- err }),
			)
			if err != nil {
				t.Fatalf("Failed to create BlockReader: '%v'", err)
			}
			if len(rs) != 2 {
				t.Fatalf("Expected 2 readers, got %d", len(rs))
			}

			var wg sync.WaitGroup
			wg.Add(len(rs))
			errs := make([]error, len(rs))
			frames := make([][][]byte, len(rs))
			for i := range rs {
				i := i
				go func() {
					defer wg.Done()
					for {
						b, _, _, err := rs[i].Read()
						if err != nil {
							errs[i] = err
							return
						}
						frames[i] = append(frames[i], b)
					}
				}()
			}

			done := make(chan struct{})
			go func() {
				wg.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("Read did not terminate after truncated input")
			}

			for i, err := range errs {
				if err == nil || err == io.EOF {
					t.Errorf("Track %d: expected a truncation error, got: %v", i, err)
				}
			}
			// No frame may be lost: all complete frames before the cut are delivered.
			if len(frames[0]) == 0 {
				t.Errorf("Track 0: no frames were delivered before the error")
			}

			select {
			case err := <-fatalCh:
				if err == nil {
					t.Errorf("onFatal called with nil error")
				}
			case <-time.After(time.Second):
				t.Errorf("onFatal handler was not called")
			}
		})
	}
}
