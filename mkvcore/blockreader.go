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
	"io"

	"github.com/at-wat/ebml-go"
)

type blockReader struct {
	f          chan *frame
	closed     chan struct{}
	trackEntry TrackEntry
}

// defaultTimecodeScale is the Matroska default value of Segment.Info.
// TimecodeScale in nanoseconds per timecode tick (1 ms).
const defaultTimecodeScale uint64 = 1000000

// laceFrameTimecode returns the timecode, in the Segment timecode unit, of
// the i-th frame (zero-based) of a laced block whose first frame is at
// blockTimecode. The per-frame duration is derived from the track
// DefaultDuration (nanoseconds) and the Segment TimecodeScale (nanoseconds
// per timecode tick).
//
// When the duration is not an integer number of timecode ticks, each frame
// offset is computed independently from its frame index
// (i * DefaultDuration / TimecodeScale) and rounded half-up, instead of
// accumulating a rounded per-frame delta. This keeps the rounding error
// bounded within a single block, prevents a drift from growing across
// blocks and clusters, and guarantees monotonically non-decreasing
// timecodes. The caller must pass a non-zero timecodeScale.
func laceFrameTimecode(blockTimecode int64, i int, defaultDuration, timecodeScale uint64) int64 {
	if defaultDuration == 0 || i == 0 {
		return blockTimecode
	}
	offset := (uint64(i)*defaultDuration + timecodeScale/2) / timecodeScale
	return blockTimecode + int64(offset)
}

func (r *blockReader) Read() (b []byte, keyframe bool, timestamp int64, err error) {
	frame, ok := <-r.f
	if !ok {
		return nil, false, 0, io.EOF
	}
	return frame.b, frame.keyframe, frame.timestamp, nil
}

func (r *blockReader) Close() error {
	close(r.closed)
	return nil
}

func (r *blockReader) TrackEntry() TrackEntry {
	return r.trackEntry
}

// NewSimpleBlockReader creates BlockReadCloserWithTrackEntry for each track specified as tracks argument.
// It reads SimpleBlock-s and BlockGroup.Block-s. Any optional data in BlockGroup are dropped.
// If you need full data, consider implementing a custom reader using ebml.Unmarshal.
//
// Note that, keyframe flag from BlockGroup.Block may be incorrect.
// If you have knowledge about this, please consider fixing it.
func NewSimpleBlockReader(r io.Reader, opts ...BlockReaderOption) ([]BlockReadCloserWithTrackEntry, error) {
	options := &BlockReaderOptions{
		BlockReadWriterOptions: BlockReadWriterOptions{
			onFatal: func(err error) {
				panic(err)
			},
		},
	}
	for _, o := range opts {
		if err := o.ApplyToBlockReaderOptions(options); err != nil {
			return nil, err
		}
	}

	var header struct {
		Segment struct {
			Info struct {
				TimecodeScale uint64 `ebml:"TimecodeScale"`
			} `ebml:"Info"`
			Tracks struct {
				TrackEntry []TrackEntry
			} `ebml:"Tracks,stop"`
		}
	}
	switch err := ebml.Unmarshal(r, &header, options.unmarshalOpts...); err {
	case ebml.ErrReadStopped:
	default:
		return nil, err
	}

	// TimecodeScale is optional; the Matroska default is 1,000,000 ns
	// (1 timecode tick = 1 ms). A zero value is invalid and treated as
	// the default to avoid division by zero.
	timecodeScale := header.Segment.Info.TimecodeScale
	if timecodeScale == 0 {
		timecodeScale = defaultTimecodeScale
	}

	var ws []BlockReadCloserWithTrackEntry
	br := make(map[uint64]*blockReader)

	for _, t := range header.Segment.Tracks.TrackEntry {
		r := &blockReader{
			f:          make(chan *frame),
			closed:     make(chan struct{}),
			trackEntry: t,
		}
		ws = append(ws, r)
		br[t.TrackNumber] = r
	}

	type blockGroup struct {
		Block             ebml.Block
		ReferencePriority uint64
	}
	type clusterReader struct {
		Timecode    chan uint64
		SimpleBlock chan ebml.Block
		BlockGroup  chan blockGroup
	}
	timecodeCh := make(chan uint64)
	blockCh := make(chan ebml.Block)
	blockGroupCh := make(chan blockGroup)
	c := struct {
		Cluster clusterReader
	}{
		Cluster: clusterReader{
			Timecode:    timecodeCh,
			SimpleBlock: blockCh,
			BlockGroup:  blockGroupCh,
		},
	}
	go func() {
		timecodeCh := timecodeCh
		blockCh := blockCh
		blockGroupCh := blockGroupCh
		// Timecode is the first child of its Cluster, so it arrives before the
		// blocks it applies to.
		var timecode uint64
	L_READ:
		for {
			var b *ebml.Block
			select {
			case tc, ok := <-timecodeCh:
				if !ok {
					timecodeCh = nil
					if blockCh == nil && blockGroupCh == nil {
						break L_READ
					}
					continue
				}
				timecode = tc
				continue
			case block, ok := <-blockCh:
				if !ok {
					blockCh = nil
					if timecodeCh == nil && blockGroupCh == nil {
						break L_READ
					}
					continue
				}
				b = &block
			case bg, ok := <-blockGroupCh:
				if !ok {
					blockGroupCh = nil
					if timecodeCh == nil && blockCh == nil {
						break L_READ
					}
					continue
				}
				b = &bg.Block
				// FIXME: This may be wrong.
				//        ReferencePriority == 0 means that the frame is not referenced.
				b.Keyframe = bg.ReferencePriority != 0
			}
			r := br[b.TrackNumber]
			blockTimecode := int64(timecode) + int64(b.Timecode)
			defaultDuration := r.trackEntry.DefaultDuration
			for l := range b.Data {
				frame := &frame{
					trackNumber: b.TrackNumber,
					keyframe:    b.Keyframe,
					timestamp: laceFrameTimecode(
						blockTimecode, l, defaultDuration, timecodeScale,
					),
					b: b.Data[l],
				}
				select {
				case r.f <- frame:
				case <-r.closed:
				}
			}
		}
		for k := range br {
			close(br[k].f)
		}
	}()
	go func() {
		defer func() {
			close(timecodeCh)
			close(blockCh)
			close(blockGroupCh)
		}()
		if err := ebml.Unmarshal(r, &c, options.unmarshalOpts...); err != nil {
			if options.onFatal != nil {
				options.onFatal(err)
			}
		}
	}()

	return ws, nil
}
