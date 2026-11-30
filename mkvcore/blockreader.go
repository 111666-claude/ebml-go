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
	"errors"
	"fmt"
	"io"

	"github.com/at-wat/ebml-go"
)

// ErrInvalidBlockGroupReference means that a BlockGroup carries reference
// information that contradicts the Matroska specification, e.g. a
// self-reference (ReferenceBlock value 0) combined with other references.
var ErrInvalidBlockGroupReference = errors.New("invalid BlockGroup reference")

// BlockGroupError describes a BlockGroup whose reference information cannot be
// used. It carries enough context (track, timestamps and the references
// themselves) to locate the offending block in the stream.
type BlockGroupError struct {
	TrackNumber     uint64
	Timestamp       int64
	ClusterTimecode uint64
	BlockTimecode   int16
	ReferenceBlocks []int64
	Err             error
}

func (e *BlockGroupError) Error() string {
	return fmt.Sprintf(
		"%s: BlockGroup at track %d, timestamp %d (cluster timecode %d, block timecode %d), references %v",
		e.Err, e.TrackNumber, e.Timestamp, e.ClusterTimecode, e.BlockTimecode, e.ReferenceBlocks,
	)
}

// Unwrap returns the underlying error.
func (e *BlockGroupError) Unwrap() error {
	return e.Err
}

// blockGroupKeyframe reports whether a BlockGroup block is a keyframe.
//
// A BlockGroup block is a keyframe exactly when it does not reference any other
// block: without a ReferenceBlock element the block can be decoded on its own
// (RFC 9559 Section 10.4). ReferencePriority is unrelated to this: it only
// states whether other blocks reference this one and with which cache
// priority (RFC 9559 Section 5.1.3.5.4), so its value must not influence the
// keyframe flag.
func blockGroupKeyframe(referenceBlocks []int64) bool {
	return len(referenceBlocks) == 0
}

// validateBlockGroupReferences rejects reference information that cannot
// describe a decodable frame. RFC 9559 Section 5.1.3.5.5 allows the value 0 to
// mark a block that cannot be decoded on its own, but only when it is the sole
// ReferenceBlock of its BlockGroup.
func validateBlockGroupReferences(referenceBlocks []int64) error {
	if len(referenceBlocks) < 2 {
		return nil
	}
	for _, r := range referenceBlocks {
		if r == 0 {
			return ErrInvalidBlockGroupReference
		}
	}
	return nil
}

// readResult is either a decoded frame or an error to be reported by Read.
type readResult struct {
	frame *frame
	err   error
}

type blockReader struct {
	f          chan readResult
	closed     chan struct{}
	trackEntry TrackEntry
}

func (r *blockReader) Read() (b []byte, keyframe bool, timestamp int64, err error) {
	res, ok := <-r.f
	if !ok {
		return nil, false, 0, io.EOF
	}
	if res.err != nil {
		return nil, false, 0, res.err
	}
	return res.frame.b, res.frame.keyframe, res.frame.timestamp, nil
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
// SimpleBlock frames keep the keyframe flag stored in the block. BlockGroup
// blocks have no keyframe flag in the file: a block is reported as a keyframe
// when its BlockGroup does not contain a ReferenceBlock, i.e. when it can be
// decoded without any other block. ReferencePriority is not used for this
// decision. A BlockGroup with contradictory reference information makes Read
// return a *BlockGroupError wrapping ErrInvalidBlockGroupReference.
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

	var ws []BlockReadCloserWithTrackEntry
	br := make(map[uint64]*blockReader)

	for _, t := range header.Segment.Tracks.TrackEntry {
		r := &blockReader{
			f:          make(chan readResult),
			closed:     make(chan struct{}),
			trackEntry: t,
		}
		ws = append(ws, r)
		br[t.TrackNumber] = r
	}

	type blockGroup struct {
		Block             ebml.Block
		ReferencePriority uint64
		ReferenceBlock    []int64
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
				if err := validateBlockGroupReferences(bg.ReferenceBlock); err != nil {
					// The reference information cannot be interpreted; report a
					// locatable error to the track instead of guessing a flag.
					if r, ok := br[b.TrackNumber]; ok {
						select {
						case r.f <- readResult{err: &BlockGroupError{
							TrackNumber:     b.TrackNumber,
							Timestamp:       int64(timecode) + int64(b.Timecode),
							ClusterTimecode: timecode,
							BlockTimecode:   b.Timecode,
							ReferenceBlocks: append([]int64(nil), bg.ReferenceBlock...),
							Err:             err,
						}}:
						case <-r.closed:
						}
					}
					continue
				}
				// A BlockGroup block is a keyframe when it depends on no other
				// block; ReferencePriority does not describe dependencies.
				b.Keyframe = blockGroupKeyframe(bg.ReferenceBlock)
			}
			r, ok := br[b.TrackNumber]
			if !ok {
				// Blocks referencing an unknown track cannot be routed.
				continue
			}
			for l := range b.Data {
				frame := &frame{
					trackNumber: b.TrackNumber,
					keyframe:    b.Keyframe,
					timestamp:   int64(timecode) + int64(b.Timecode),
					b:           b.Data[l],
				}
				select {
				case r.f <- readResult{frame: frame}:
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
