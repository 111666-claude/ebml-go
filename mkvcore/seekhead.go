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

	"github.com/at-wat/ebml-go"
)

func setSeekHead(header *flexHeader, withCues bool, opts ...ebml.MarshalOption) (segmentDataStart, durationElementPos, cuesSeekPositionPos uint64, err error) {
	infoPos := new(uint64)
	tracksPos := new(uint64)
	header.Segment.SeekHead = &seekHeadFixed{}
	if header.Segment.Info != nil {
		header.Segment.SeekHead.Seek = append(header.Segment.SeekHead.Seek, seekFixed{
			SeekID:       ebml.ElementInfo.Bytes(),
			SeekPosition: infoPos,
		})
	}
	header.Segment.SeekHead.Seek = append(header.Segment.SeekHead.Seek, seekFixed{
		SeekID:       ebml.ElementTracks.Bytes(),
		SeekPosition: tracksPos,
	})
	var cuesPos *uint64
	if withCues {
		cuesPos = new(uint64)
		header.Segment.SeekHead.Seek = append(header.Segment.SeekHead.Seek, seekFixed{
			SeekID:       ebml.ElementCues.Bytes(),
			SeekPosition: cuesPos,
		})
	}

	var segmentPos uint64
	hook := func(e *ebml.Element) {
		switch e.Name {
		case "SeekHead":
			// SeekHead position is the top of the Segment contents.
			// Origin of the segment position is here.
			segmentPos = e.Position
		case "Info":
			*infoPos = e.Position - segmentPos
		case "Tracks":
			*tracksPos = e.Position - segmentPos
		}
	}

	optsWithHook := append([]ebml.MarshalOption{}, opts...)
	optsWithHook = append(optsWithHook, ebml.WithElementWriteHooks(hook))

	var buf bytes.Buffer
	if err := ebml.Marshal(header, &buf, optsWithHook...); err != nil {
		return 0, 0, 0, err
	}

	// The Void (reserved for Cues) starts right after the header.
	// Its position relative to segment data start is the SeekPosition for Cues.
	if cuesPos != nil {
		*cuesPos = uint64(buf.Len()) - segmentPos

		// Locate the SeekPosition data bytes of the Cues Seek entry so they can
		// be overwritten in place when the Cues are relocated.
		// Wire layout of the Seek entry:
		//   SeekID ID (0x53 0xAB) + 1-byte VINT size + Cues Element ID
		//   (0x1C 0x53 0xBB 0x6B, 4 bytes) + SeekPosition ID (0x53 0xAC)
		//   + size VINT (0x88, fixed by seekFixed's size=8) + 8 data bytes.
		// The scan returns the data offset, which is what the relocation code
		// rewrites.
		cuesID := ebml.ElementCues.Bytes()
		cuesSeekPattern := bytes.Join([][]byte{
			ebml.ElementSeekID.Bytes(),
			{0x80 | byte(len(cuesID))},
			cuesID,
			ebml.ElementSeekPosition.Bytes(),
		}, nil)
		idx := bytes.Index(buf.Bytes(), cuesSeekPattern)
		if idx < 0 {
			return 0, 0, 0, ErrCuesSeekEntryNotFound
		}
		// Skip the SeekPosition element ID (end of pattern) and its one-byte
		// size VINT (always 0x88 for the fixed size=8 field) to reach the data.
		cuesSeekPositionPos = uint64(idx) + uint64(len(cuesSeekPattern)) + 1
	}

	// Find Duration element position by scanning the temporary buffer.
	// We can't use the hook because child element positions don't account
	// for the parent's VINT size (which is written after content for
	// known-size elements). Byte scanning the buffer is exact.
	// Duration element: ID 0x44 0x89, VINT 0x88 (8-byte float64).
	durationPattern := []byte{0x44, 0x89, 0x88}
	if idx := bytes.Index(buf.Bytes(), durationPattern); idx >= 0 {
		durationElementPos = uint64(idx)
	}

	return segmentPos, durationElementPos, cuesSeekPositionPos, nil
}
