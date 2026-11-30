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
	"io"
	"sync"

	"github.com/at-wat/ebml-go"
)

// errBlockReaderStopped is used internally to stop the background unmarshaler
// once all of the returned readers have been closed.
var errBlockReaderStopped = errors.New("block reader stopped")

type blockReader struct {
	mu         sync.Mutex
	cond       *sync.Cond
	buf        []*frame
	closed     bool
	ended      bool
	err        error
	trackEntry TrackEntry
	onClose    func()
	closeOnce  sync.Once
}

func (r *blockReader) Read() (b []byte, keyframe bool, timestamp int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	for {
		if r.closed {
			return nil, false, 0, io.EOF
		}
		if len(r.buf) > 0 {
			f := r.buf[0]
			r.buf[0] = nil
			r.buf = r.buf[1:]
			return f.b, f.keyframe, f.timestamp, nil
		}
		if r.ended {
			// Frames decoded before the stream terminated are delivered
			// first; only then the termination reason is reported.
			if r.err != nil {
				return nil, false, 0, r.err
			}
			// Clean end of the stream.
			return nil, false, 0, io.EOF
		}
		r.cond.Wait()
	}
}

func (r *blockReader) Close() error {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		r.buf = nil
		r.cond.Broadcast()
	}
	r.mu.Unlock()

	// Close may be called multiple times, possibly concurrently.
	r.closeOnce.Do(func() {
		if r.onClose != nil {
			r.onClose()
		}
	})
	return nil
}

func (r *blockReader) TrackEntry() TrackEntry {
	return r.trackEntry
}

// push appends a decoded frame to the reader's queue. Frames for a reader that
// is already closed or has ended are dropped.
// It never blocks so that one slow track can never stall the other tracks or
// the background unmarshaler.
func (r *blockReader) push(f *frame) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.ended {
		return
	}
	r.buf = append(r.buf, f)
	r.cond.Signal()
}

// finish marks the underlying stream as terminated, waking up a pending Read.
func (r *blockReader) finish(err error) {
	r.mu.Lock()
	r.ended = true
	r.err = err
	r.cond.Broadcast()
	r.mu.Unlock()
}

// readerControl tracks how many readers are still open so that the background
// unmarshaler can be stopped once every reader has been closed.
type readerControl struct {
	mu        sync.Mutex
	remaining int
	stop      chan struct{}
	stopOnce  sync.Once
}

func newReaderControl(n int) *readerControl {
	c := &readerControl{
		remaining: n,
		stop:      make(chan struct{}),
	}
	if n == 0 {
		// No reader will ever call readerClosed; stop immediately.
		c.stopOnce.Do(func() { close(c.stop) })
	}
	return c
}

func (c *readerControl) readerClosed() {
	c.mu.Lock()
	c.remaining--
	last := c.remaining <= 0
	c.mu.Unlock()
	if last {
		c.stopOnce.Do(func() { close(c.stop) })
	}
}

// stopReader stops reading the underlying stream when stop is closed.
type stopReader struct {
	r    io.Reader
	stop <-chan struct{}
}

func (s *stopReader) Read(p []byte) (int, error) {
	select {
	case <-s.stop:
		return 0, errBlockReaderStopped
	default:
		return s.r.Read(p)
	}
}

// NewSimpleBlockReader creates BlockReadCloserWithTrackEntry for each track specified as tracks argument.
// It reads SimpleBlock-s and BlockGroup.Block-s. Any optional data in BlockGroup are dropped.
// If you need full data, consider implementing a custom reader using ebml.Unmarshal.
//
// A decoding error after the track header is returned by Read of the affected
// tracks (the error can be inspected with errors.Is/errors.As). A normal end of
// the stream is reported as io.EOF. Read returns io.EOF after Close.
//
// Note that, keyframe flag from BlockGroup.Block may be incorrect.
// If you have knowledge about this, please consider fixing it.
func NewSimpleBlockReader(r io.Reader, opts ...BlockReaderOption) ([]BlockReadCloserWithTrackEntry, error) {
	options := &BlockReaderOptions{}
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

	control := newReaderControl(len(header.Segment.Tracks.TrackEntry))

	var ws []BlockReadCloserWithTrackEntry
	br := make(map[uint64]*blockReader)

	for _, t := range header.Segment.Tracks.TrackEntry {
		r := &blockReader{
			trackEntry: t,
			onClose:    control.readerClosed,
		}
		r.cond = sync.NewCond(&r.mu)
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

	// done receives the unmarshaler result. It is buffered so that a blocking
	// onFatal handler can never prevent the readers from terminating.
	done := make(chan error, 1)

	go func() {
		// Timecode is the first child of its Cluster, and channel sends are
		// synchronous, so the timecode arrives before the blocks it applies to.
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

			// Blocks referencing an unknown track are ignored. This can happen
			// with malformed input and must not crash the background reader.
			r, ok := br[b.TrackNumber]
			if !ok {
				continue
			}
			for l := range b.Data {
				frame := &frame{
					trackNumber: b.TrackNumber,
					keyframe:    b.Keyframe,
					timestamp:   int64(timecode) + int64(b.Timecode),
					b:           b.Data[l],
				}
				r.push(frame)
			}
		}

		// Wait for the unmarshaler to report how the stream terminated, then
		// propagate it to every reader. Any frames decoded before the failure
		// are already queued and will be returned before the error.
		streamErr := <-done
		for _, r := range br {
			r.finish(streamErr)
		}
	}()

	go func() {
		err := ebml.Unmarshal(&stopReader{r: r, stop: control.stop}, &c, options.unmarshalOpts...)
		close(timecodeCh)
		close(blockCh)
		close(blockGroupCh)

		if err != nil && !errors.Is(err, errBlockReaderStopped) && options.onFatal != nil {
			// Run the user-provided callback in its own goroutine so that a
			// blocking handler cannot stall the readers or the stream
			// termination. Readers still observe the decode error through Read.
			fatal := make(chan struct{})
			go func() {
				defer close(fatal)
				options.onFatal(err)
			}()
			select {
			case <-fatal:
			case <-control.stop:
				// All readers are gone; no one is waiting for the callback.
			}
		}

		done <- err
	}()

	return ws, nil
}
