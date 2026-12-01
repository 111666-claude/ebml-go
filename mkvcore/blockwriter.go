// Copyright 2019 The ebml-go authors.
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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"

	"github.com/at-wat/ebml-go"
)

// ErrIgnoreOldFrame means that a frame has too old timestamp and ignored.
var ErrIgnoreOldFrame = errors.New("too old frame")

// cuesError chains a Cues finalization error with the underlying I/O error
// while remaining compatible with Go versions older than 1.13 (no %w verb).
type cuesError struct {
	msg string
	err error
}

func (e *cuesError) Error() string {
	return e.msg + ": " + e.err.Error()
}

// Unwrap returns the underlying error. Used by errs.Is on all supported Go
// versions.
func (e *cuesError) Unwrap() error {
	return e.err
}

type blockWriter struct {
	trackNumber uint64
	f           chan *frame
	wg          *sync.WaitGroup
	fin         chan struct{}
}

type frame struct {
	trackNumber uint64
	keyframe    bool
	timestamp   int64
	b           []byte
}

func (w *blockWriter) Write(keyframe bool, timestamp int64, b []byte) (int, error) {
	w.f <- &frame{
		trackNumber: w.trackNumber,
		keyframe:    keyframe,
		timestamp:   timestamp,
		b:           b,
	}
	return len(b), nil
}

func (w *blockWriter) Close() error {
	w.wg.Done()

	// If it is the last writer, block until closing output writer.
	w.fin <- struct{}{}

	return nil
}

// TrackDescription stores track number and its TrackEntry struct.
type TrackDescription struct {
	TrackNumber uint64
	TrackEntry  interface{}
}

// NewSimpleBlockWriter creates BlockWriteCloser for each track specified as tracks argument.
// Blocks will be written to the writer as EBML SimpleBlocks.
// Given io.WriteCloser will be closed automatically; don't close it by yourself.
// Frames written to each track must be sorted by their timestamp.
func NewSimpleBlockWriter(w0 io.WriteCloser, tracks []TrackDescription, opts ...BlockWriterOption) ([]BlockWriteCloser, error) {
	options := &BlockWriterOptions{
		BlockReadWriterOptions: BlockReadWriterOptions{
			onFatal: func(err error) {
				panic(err)
			},
		},
		ebmlHeader:         nil,
		segmentInfo:        nil,
		interceptor:        nil,
		seekHead:           false,
		minClusterDuration: 0,
		maxClusterDuration: 0x7FFF,
	}
	for _, o := range opts {
		if err := o.ApplyToBlockWriterOptions(options); err != nil {
			return nil, err
		}
	}

	// Validate Cues requirements
	var seeker io.WriteSeeker
	if options.cuesFullIndex && options.cuesReservedSize == 0 {
		return nil, ErrCuesFullIndexRequiresCues
	}
	if options.cuesReservedSize > 0 {
		if !options.seekHead {
			return nil, ErrCuesRequiresSeekHead
		}
		var ok bool
		seeker, ok = w0.(io.WriteSeeker)
		if !ok {
			return nil, ErrCuesRequiresSeeker
		}
	}

	w := &writerWithSizeCount{w: w0}

	header := flexHeader{
		Header: options.ebmlHeader,
		Segment: flexSegment{
			Info: options.segmentInfo,
		},
	}
	for _, t := range tracks {
		header.Segment.Tracks.TrackEntry = append(header.Segment.Tracks.TrackEntry, t.TrackEntry)
	}

	// When Cues are enabled and segmentInfo supports it, set a placeholder
	// Duration so the marshaler includes the element in the output.
	// We'll overwrite it with the real value at finalization.
	if options.cuesReservedSize > 0 {
		if ds, ok := options.segmentInfo.(durationSettable); ok {
			ds.SetDuration(math.SmallestNonzeroFloat64)
		}
	}

	var durationElementPos uint64
	var cuesSeekPositionPos uint64
	var segmentDataStart uint64
	if options.seekHead {
		var err error
		// The positions returned by setSeekHead are absolute file offsets:
		// it marshals the full header (including the Segment element wrapper)
		// and the marshal hook reports positions from the start of the output.
		segmentDataStart, durationElementPos, cuesSeekPositionPos, err =
			setSeekHead(&header, options.cuesReservedSize > 0, options.marshalOpts...)
		if err != nil {
			return nil, err
		}
	}
	if err := ebml.Marshal(&header, w, options.marshalOpts...); err != nil {
		return nil, err
	}

	// Reserve space for Cues by writing a Void element
	var cuesReservedStart uint64
	var posAfterHeader uint64
	if options.cuesReservedSize > 0 {
		cuesReservedStart = uint64(w.Size())
		if err := writeVoidElement(w, options.cuesReservedSize); err != nil {
			return nil, err
		}
	}
	posAfterHeader = uint64(w.Size())

	w.Clear()

	ch := make(chan *frame)
	fin := make(chan struct{}, len(tracks)-1)
	wg := sync.WaitGroup{}
	var ws []BlockWriteCloser
	var fw []BlockWriter
	var fr []BlockReader

	for _, t := range tracks {
		wg.Add(1)
		var chSrc chan *frame
		if options.interceptor == nil {
			chSrc = ch
		} else {
			chSrc = make(chan *frame)
			fr = append(fr, &filterReader{chSrc})
			fw = append(fw, &filterWriter{t.TrackNumber, ch})
		}
		ws = append(ws, &blockWriter{
			trackNumber: t.TrackNumber,
			f:           chSrc,
			wg:          &wg,
			fin:         fin,
		})
	}

	filterFlushed := make(chan struct{})
	if options.interceptor != nil {
		go func() {
			options.interceptor.Intercept(fr, fw)
			close(filterFlushed)
		}()
	} else {
		close(filterFlushed)
	}

	closed := make(chan struct{})
	go func() {
		wg.Wait()
		for _, c := range fr {
			c.(*filterReader).close()
		}
		<-filterFlushed
		close(closed)
	}()

	go func() {
		const invalidTimestamp = int64(0x7FFFFFFFFFFFFFFF)
		tc0 := invalidTimestamp
		tc1 := invalidTimestamp
		lastTc := int64(0)

		// Cues tracking state
		runningPos := posAfterHeader
		var cuePoints []cuePoint
		// currentCue is the CuePoint owned by the Cluster currently being
		// written. Keyframes of additional tracks landing in the same Cluster
		// extend it instead of creating duplicate CuePoints at the same time.
		var currentCue *cuePoint
		cueTrackSeen := func(cp *cuePoint, track uint64) bool {
			for _, p := range cp.CueTrackPositions {
				if p.CueTrack == track {
					return true
				}
			}
			return false
		}

		defer func() {
			// Finalize WebM
			if tc0 == invalidTimestamp {
				// No data written
				tc0 = 0
			}
			cluster := struct {
				Cluster simpleBlockCluster `ebml:"Cluster,size=unknown"`
			}{
				Cluster: simpleBlockCluster{
					Timecode: uint64(lastTc - tc0),
					PrevSize: uint64(w.Size()),
				},
			}
			if err := ebml.Marshal(&cluster, w, options.marshalOpts...); err != nil {
				if options.onFatal != nil {
					options.onFatal(err)
				}
			}

			// Finalize Cues: into the reserved space when they fit, otherwise
			// downsampled (default) or relocated at the end of the Segment
			// (WithCuesFullIndex).
			if options.cuesReservedSize > 0 && len(cuePoints) > 0 {
				finalizeCues(
					seeker, cuePoints, options.marshalOpts,
					cuesReservedStart, options.cuesReservedSize,
					segmentDataStart, cuesSeekPositionPos,
					options.cuesFullIndex, options.onFatal,
				)
			}

			// Overwrite the placeholder Duration with the real value.
			// Duration element layout: 2-byte ID (0x44 0x89) + 1-byte VINT (0x88) + 8-byte float64.
			if durationElementPos > 0 && seeker != nil {
				duration := float64(lastTc - tc0)
				var buf [8]byte
				binary.BigEndian.PutUint64(buf[:], math.Float64bits(duration))
				if _, err := seeker.Seek(int64(durationElementPos)+3, io.SeekStart); err != nil {
					if options.onFatal != nil {
						options.onFatal(err)
					}
				} else if _, err := seeker.Write(buf[:]); err != nil {
					if options.onFatal != nil {
						options.onFatal(err)
					}
				} else if _, err := seeker.Seek(0, io.SeekEnd); err != nil {
					if options.onFatal != nil {
						options.onFatal(err)
					}
				}
			}

			w.Close()
			<-fin // read one data to release blocked Close()
		}()

	L_WRITE:
		for {
			select {
			case <-closed:
				break L_WRITE
			case f := <-ch:
				if tc0 == invalidTimestamp {
					tc0 = f.timestamp
				}
				lastTc = f.timestamp
				tc := f.timestamp - tc1
				if tc1 == invalidTimestamp ||
					tc >= options.maxClusterDuration ||
					(f.trackNumber == options.mainTrackNumber && tc >= options.minClusterDuration && f.keyframe) {
					// Create new Cluster
					tc1 = f.timestamp
					tc = 0

					// Collect CuePoint before Clear
					if options.cuesReservedSize > 0 {
						runningPos += uint64(w.Size())
						cuePoints = append(cuePoints, cuePoint{
							CueTime: uint64(tc1 - tc0),
							CueTrackPositions: []cueTrackPosition{{
								CueTrack:           f.trackNumber,
								CueClusterPosition: runningPos - segmentDataStart,
							}},
						})
						currentCue = &cuePoints[len(cuePoints)-1]
					}

					cluster := struct {
						Cluster simpleBlockCluster `ebml:"Cluster,size=unknown"`
					}{
						Cluster: simpleBlockCluster{
							Timecode: uint64(tc1 - tc0),
							PrevSize: uint64(w.Size()),
						},
					}
					w.Clear()
					if err := ebml.Marshal(&cluster, w, options.marshalOpts...); err != nil {
						if options.onFatal != nil {
							options.onFatal(err)
						}
						return
					}
				}
				// A keyframe of another track starting the same Cluster gets
				// its own CueTrackPosition in the current CuePoint, so several
				// tracks can seek to the same timestamp without duplicating
				// CuePoints. Non-keyframes cannot be used as seek targets.
				if options.cuesReservedSize > 0 && currentCue != nil &&
					f.keyframe && !cueTrackSeen(currentCue, f.trackNumber) {
					currentCue.CueTrackPositions = append(
						currentCue.CueTrackPositions,
						cueTrackPosition{
							CueTrack:           f.trackNumber,
							CueClusterPosition: runningPos - segmentDataStart,
						},
					)
				}
				if tc <= -0x7FFF {
					// Ignore too old frame
					if options.onError != nil {
						options.onError(ErrIgnoreOldFrame)
					}
					continue
				}

				b := struct {
					Block ebml.Block `ebml:"SimpleBlock"`
				}{
					ebml.Block{
						TrackNumber: f.trackNumber,
						Timecode:    int16(tc),
						Keyframe:    f.keyframe,
						Data:        [][]byte{f.b},
					},
				}
				// Write SimpleBlock to the file
				if err := ebml.Marshal(&b, w, options.marshalOpts...); err != nil {
					if options.onFatal != nil {
						options.onFatal(err)
					}
					return
				}
			}
		}
	}()

	return ws, nil
}

// writeVoidElement writes an EBML Void element of exactly totalSize bytes.
// Always uses 8-byte VINT for simplicity; callers must ensure totalSize >= 9.
func writeVoidElement(w io.Writer, totalSize int) error {
	buf := make([]byte, totalSize)
	buf[0] = 0xEC // Void Element ID
	dataSize := uint64(totalSize - 9)
	buf[1] = 0x01
	buf[2] = byte(dataSize >> 48)
	buf[3] = byte(dataSize >> 40)
	buf[4] = byte(dataSize >> 32)
	buf[5] = byte(dataSize >> 24)
	buf[6] = byte(dataSize >> 16)
	buf[7] = byte(dataSize >> 8)
	buf[8] = byte(dataSize)
	_, err := w.Write(buf)
	return err
}

// marshalCues encodes a Cues element containing cuePoints.
func marshalCues(cuePoints []cuePoint, marshalOpts []ebml.MarshalOption) ([]byte, error) {
	cuesData := struct {
		Cues cues `ebml:"Cues"`
	}{
		Cues: cues{CuePoint: cuePoints},
	}
	var buf bytes.Buffer
	if err := ebml.Marshal(&cuesData, &buf, marshalOpts...); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// downsampleCuePoints keeps every second CuePoint (including the first one),
// preserving the start of the indexed range.
func downsampleCuePoints(cuePoints []cuePoint) []cuePoint {
	ds := make([]cuePoint, 0, (len(cuePoints)+1)/2)
	for i := 0; i < len(cuePoints); i += 2 {
		ds = append(ds, cuePoints[i])
	}
	return ds
}

// finalizeCues writes the Cues index once all Clusters are on disk.
//
// The full set of CuePoints is written into the reserved Void area whenever it
// fits, leaving the original on-disk layout untouched. If it does not fit:
//   - fullIndex=false (default): CuePoints are progressively downsampled until
//     they fit. If not even a single CuePoint fits, the reserved Void area is
//     left as-is rather than emitting a corrupt index.
//   - fullIndex=true: the complete Cues element is appended at the end of the
//     Segment and the SeekHead entry for Cues is repointed to it. The reserved
//     area remains a valid Void element.
//
// Any failure is reported through onFatal; on failure the file never contains
// an index pointing at the old reserved Void that is not actually a Cues
// element there.
func finalizeCues(
	seeker io.WriteSeeker,
	cuePoints []cuePoint,
	marshalOpts []ebml.MarshalOption,
	reservedStart uint64, reservedSize int,
	segmentDataStart, cuesSeekPositionPos uint64,
	fullIndex bool,
	onFatal func(error),
) {
	cuesBytes, err := marshalCues(cuePoints, marshalOpts)
	if err != nil {
		if onFatal != nil {
			onFatal(err)
		}
		return
	}

	// Fast path: the complete index fits the reserved space.
	if fit, err := writeCuesIfFits(seeker, cuesBytes, reservedStart, reservedSize); err != nil {
		if onFatal != nil {
			onFatal(err)
		}
		return
	} else if fit {
		return
	}

	if fullIndex {
		if err := relocateCues(seeker, cuesBytes, segmentDataStart, cuesSeekPositionPos); err != nil {
			if onFatal != nil {
				onFatal(err)
			}
		}
		return
	}

	// Default behavior: downsample until the index fits the reserved space.
	ds := cuePoints
	for len(ds) > 1 {
		ds = downsampleCuePoints(ds)
		dsBytes, err := marshalCues(ds, marshalOpts)
		if err != nil {
			if onFatal != nil {
				onFatal(err)
			}
			return
		}
		fit, err := writeCuesIfFits(seeker, dsBytes, reservedStart, reservedSize)
		if err != nil {
			if onFatal != nil {
				onFatal(err)
			}
			return
		}
		if fit {
			return
		}
	}

	// Not even one CuePoint fits: keep the reserved Void untouched so the
	// SeekHead keeps pointing at a parseable element instead of a broken Cues.
	if _, err := seeker.Seek(0, io.SeekEnd); err != nil && onFatal != nil {
		onFatal(err)
	}
}

// writeCuesIfFits writes cuesBytes into the reserved area when the whole Cues
// element fits, padding the remainder with a Void element. It returns
// fit=false without writing anything when the Cues element is too large or
// when the remaining space would be smaller than the minimum Void element.
func writeCuesIfFits(
	seeker io.WriteSeeker,
	cuesBytes []byte,
	reservedStart uint64, reservedSize int,
) (bool, error) {
	remaining := reservedSize - len(cuesBytes)
	if remaining < 0 || (remaining > 0 && remaining < 9) {
		// Make sure the file cursor stays at the end regardless of the caller.
		if _, err := seeker.Seek(0, io.SeekEnd); err != nil {
			return false, err
		}
		return false, nil
	}

	if _, err := seeker.Seek(int64(reservedStart), io.SeekStart); err != nil {
		return false, err
	}
	if _, err := seeker.Write(cuesBytes); err != nil {
		return false, err
	}
	if remaining > 0 {
		if err := writeVoidElement(seeker, remaining); err != nil {
			return false, err
		}
	}
	if _, err := seeker.Seek(0, io.SeekEnd); err != nil {
		return false, err
	}
	return true, nil
}

// relocateCues appends the full Cues element at the current end of the Segment
// and rewrites the SeekHead Cues SeekPosition (an 8-byte VINT) to point at it.
// The previously reserved Void area is not modified, and no Cluster is moved.
// The SeekHead is only rewritten after the new Cues element is fully written,
// so a failed write can never leave the SeekHead pointing at partial data.
func relocateCues(
	seeker io.WriteSeeker,
	cuesBytes []byte,
	segmentDataStart, cuesSeekPositionPos uint64,
) error {
	endPos, err := seeker.Seek(0, io.SeekEnd)
	if err != nil {
		return &cuesError{ErrCuesRelocateFailed.Error() + ": seek end", err}
	}
	n, err := seeker.Write(cuesBytes)
	if err != nil {
		return &cuesError{ErrCuesRelocateFailed.Error() + ": write cues", err}
	}
	if n != len(cuesBytes) {
		return &cuesError{
			ErrCuesRelocateFailed.Error(),
			fmt.Errorf("short write (%d/%d)", n, len(cuesBytes)),
		}
	}

	// SeekPosition is relative to the start of the Segment data.
	// The on-disk SeekPosition element keeps its 0x88 size VINT (eight content
	// bytes), so the position is written as a plain eight-byte big-endian
	// unsigned integer. This preserves the parent Seek element's fixed content
	// size and is exactly how an eight-byte size-tagged uint is decoded.
	relPos := uint64(endPos) - segmentDataStart
	content := [8]byte{
		byte(relPos >> 56),
		byte(relPos >> 48),
		byte(relPos >> 40),
		byte(relPos >> 32),
		byte(relPos >> 24),
		byte(relPos >> 16),
		byte(relPos >> 8),
		byte(relPos),
	}

	// cuesSeekPositionPos points at the content bytes, right after the element
	// ID and its 0x88 size VINT. Only the eight content bytes are rewritten;
	// the Seek element length therefore stays unchanged.
	if _, err := seeker.Seek(int64(cuesSeekPositionPos), io.SeekStart); err != nil {
		return &cuesError{ErrCuesRelocateFailed.Error() + ": seek seekhead", err}
	}
	if _, err := seeker.Write(content[:]); err != nil {
		return &cuesError{ErrCuesRelocateFailed.Error() + ": rewrite seekhead", err}
	}
	if _, err := seeker.Seek(0, io.SeekEnd); err != nil {
		return &cuesError{ErrCuesRelocateFailed.Error() + ": seek end", err}
	}
	return nil
}
