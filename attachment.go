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

package ebml

import (
	"errors"
	"io"
)

// Attachment metadata errors.
var (
	// ErrAttachmentNotFound means that no AttachedFile has the requested FileUID.
	ErrAttachmentNotFound = errors.New("attachment not found")
	// ErrDuplicateAttachment means that multiple AttachedFiles have the same FileUID.
	ErrDuplicateAttachment = errors.New("duplicate attachment UID")
	// ErrMissingRequiredField means that an AttachedFile lacks a mandatory child element.
	ErrMissingRequiredField = errors.New("missing required field")
)

// maxAttachmentScanDepth bounds recursion into nested unknown-size master
// elements so a pathological document cannot exhaust the stack.
const maxAttachmentScanDepth = 64

// elementEnd computes the exclusive end offset of an element starting at pos
// with the given header and payload size. It returns false when the addition
// overflows int64, which means the declared size cannot fit in the addressable
// stream.
func elementEnd(pos int64, headerSize, size uint64) (int64, bool) {
	end, ok := addChecked(pos, int64(headerSize))
	if !ok {
		return 0, false
	}
	end, ok = addChecked(end, int64(size))
	if !ok {
		return 0, false
	}
	return end, true
}

// addChecked returns a+b and false when the signed addition overflows.
func addChecked(a, b int64) (int64, bool) {
	s := a + b
	if (b > 0 && s < a) || (b < 0 && s > a) {
		return 0, false
	}
	return s, true
}

// Attachment is the metadata of a Matroska AttachedFile element.
//
// The FileData payload itself is never loaded by ListAttachments. Use Open or
// the package-level OpenAttachment function to stream the raw bytes.
type Attachment struct {
	// FileName is the value of the FileName element.
	FileName string
	// MimeType is the value of the FileMimeType element.
	MimeType string
	// UID is the value of the FileUID element.
	UID uint64
	// Size is the byte length of the FileData element payload.
	Size uint64

	// dataOffset is the absolute byte offset of the FileData payload.
	dataOffset int64
	// seeker is the source the payload is read from. It is nil for attachments
	// created outside of ListAttachments.
	seeker io.ReadSeeker
}

// Open returns a Reader streaming the raw FileData bytes of the attachment.
//
// The returned Reader is limited to the attachment payload and never reads
// past its end: reading until io.EOF yields exactly Attachment.Size bytes.
// The caller controls how many bytes are read. The source is seeked to the
// payload on every call, so the returned Readers must not be used concurrently.
func (a *Attachment) Open() (io.Reader, error) {
	if a.seeker == nil {
		return nil, wrapErrorf(errors.New("attachment is not bound to a source"),
			"opening attachment UID %d", a.UID)
	}
	if _, err := a.seeker.Seek(a.dataOffset, io.SeekStart); err != nil {
		return nil, wrapErrorf(err, "seeking attachment UID %d", a.UID)
	}
	return io.LimitReader(a.seeker, int64(a.Size)), nil
}

// ListAttachments enumerates AttachedFile elements in a seekable EBML stream,
// typically a Matroska file.
//
// The function reads only element headers and the small scalar metadata
// elements (FileUID, FileName, FileMimeType). FileData payloads are skipped
// with Seek instead of being read, so listing a file never loads a large
// attachment into memory. The seek position of r is restored to its original
// value before the function returns.
//
// An error is returned on malformed structure: element sizes exceeding their
// parent, unknown sizes on non-master elements, truncated headers or missing
// mandatory AttachedFile fields. Media blocks are not parsed and existing
// block-based readers are unaffected.
func ListAttachments(r io.ReadSeeker) ([]Attachment, error) {
	start, err := r.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, wrapErrorf(err, "recording stream position")
	}

	attachments, err := scanAttachments(r, -1, 0)
	if _, seekErr := r.Seek(start, io.SeekStart); seekErr != nil && err == nil {
		return nil, wrapErrorf(seekErr, "restoring stream position")
	}
	if err != nil {
		return nil, err
	}
	return attachments, nil
}

// OpenAttachment finds the AttachedFile having the given FileUID and returns a
// Reader streaming its raw FileData bytes.
//
// The metadata scan performed to locate the attachment does not read any
// FileData payload. The returned Reader is limited to the attachment payload;
// reading until io.EOF yields exactly Attachment.Size bytes and the amount read
// is controlled by the caller.
//
// ErrAttachmentNotFound is returned if no attachment has the UID, and
// ErrDuplicateAttachment if more than one attachment has it.
func OpenAttachment(r io.ReadSeeker, uid uint64) (io.Reader, *Attachment, error) {
	attachments, err := ListAttachments(r)
	if err != nil {
		return nil, nil, err
	}
	var found *Attachment
	for i := range attachments {
		if attachments[i].UID != uid {
			continue
		}
		if found != nil {
			return nil, nil, wrapErrorf(ErrDuplicateAttachment,
				"opening attachment UID %d", uid)
		}
		found = &attachments[i]
	}
	if found == nil {
		return nil, nil, wrapErrorf(ErrAttachmentNotFound,
			"opening attachment UID %d", uid)
	}
	rd, err := found.Open()
	if err != nil {
		return nil, nil, err
	}
	return rd, found, nil
}

// scanAttachments walks the EBML tree starting at the current position of r.
// end is the exclusive absolute offset of the current parent, or -1 when the
// end is unknown (streaming master). It returns all attachments found in any
// nested Attachments element, without consuming FileData payload bytes.
func scanAttachments(r io.ReadSeeker, end int64, depth int) ([]Attachment, error) {
	if depth > maxAttachmentScanDepth {
		return nil, wrapErrorf(ErrInvalidElementSize,
			"master element nesting exceeds %d levels", maxAttachmentScanDepth)
	}
	vd := &valueDecoder{}
	var attachments []Attachment

	for {
		pos, err := r.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, wrapErrorf(err, "reading element position")
		}
		if end >= 0 && pos >= end {
			return attachments, nil
		}

		id, idLen, err := vd.readVUInt(r)
		if err != nil {
			if err == io.ErrUnexpectedEOF {
				// Clean end of the stream (or of an unknown-size master).
				return attachments, nil
			}
			return nil, wrapErrorf(err, "reading element ID at offset %d", pos)
		}
		def, known := revTable[uint32(id)]
		if !known {
			return nil, wrapErrorf(ErrUnknownElement,
				"scanning element 0x%x at offset %d", id, pos)
		}

		size, sizeLen, err := vd.readDataSize(r)
		if err != nil {
			if err == io.ErrUnexpectedEOF {
				return nil, wrapErrorf(io.ErrUnexpectedEOF,
					"reading data size of %s at offset %d", def.e, pos)
			}
			return nil, wrapErrorf(err,
				"reading data size of %s at offset %d", def.e, pos)
		}
		headerSize := uint64(idLen + sizeLen)
		elemEnd, ok := elementEnd(pos, headerSize, size)
		if !ok {
			return nil, wrapErrorf(ErrInvalidElementSize,
				"%s at offset %d has a size that overflows the address space", def.e, pos)
		}
		if end >= 0 && uint64(elemEnd) > uint64(end) {
			return nil, wrapErrorf(ErrInvalidElementSize,
				"%s at offset %d extends past its parent", def.e, pos)
		}
		if size == SizeUnknown {
			if def.t != DataTypeMaster {
				return nil, wrapErrorf(ErrInvalidElementSize,
					"unknown size %s at offset %d", def.e, pos)
			}
			// Unknown-size master: recurse without a fixed boundary.
			if def.e == ElementAttachments {
				children, err := scanAttachedFiles(r, -1, depth+1)
				if err != nil {
					return nil, err
				}
				attachments = append(attachments, children...)
				continue
			}
			children, err := scanAttachments(r, -1, depth+1)
			if err != nil {
				return nil, err
			}
			attachments = append(attachments, children...)
			continue
		}

		switch {
		case def.e == ElementAttachments:
			children, err := scanAttachedFiles(r, elemEnd, depth+1)
			if err != nil {
				return nil, err
			}
			attachments = append(attachments, children...)
		case def.t == DataTypeMaster:
			children, err := scanAttachments(r, elemEnd, depth+1)
			if err != nil {
				return nil, err
			}
			attachments = append(attachments, children...)
		default:
			if err := skipBytes(r, size); err != nil {
				return nil, wrapErrorf(err, "skipping %s at offset %d", def.e, pos)
			}
		}
	}
}

// scanAttachedFiles walks the children of an Attachments master. end is the
// master's exclusive end offset, or -1 for an unknown-size master.
func scanAttachedFiles(r io.ReadSeeker, end int64, depth int) ([]Attachment, error) {
	if depth > maxAttachmentScanDepth {
		return nil, wrapErrorf(ErrInvalidElementSize,
			"master element nesting exceeds %d levels", maxAttachmentScanDepth)
	}
	vd := &valueDecoder{}
	var attachments []Attachment

	for {
		pos, err := r.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, wrapErrorf(err, "reading element position")
		}
		if end >= 0 && pos >= end {
			return attachments, nil
		}

		id, idLen, err := vd.readVUInt(r)
		if err != nil {
			if err == io.ErrUnexpectedEOF {
				if end < 0 {
					return attachments, nil
				}
				return nil, wrapErrorf(io.ErrUnexpectedEOF,
					"reading AttachedFile ID at offset %d", pos)
			}
			return nil, wrapErrorf(err, "reading AttachedFile ID at offset %d", pos)
		}
		def, known := revTable[uint32(id)]
		if !known {
			return nil, wrapErrorf(ErrUnknownElement,
				"scanning element 0x%x at offset %d", id, pos)
		}

		size, sizeLen, err := vd.readDataSize(r)
		if err != nil {
			if err == io.ErrUnexpectedEOF {
				return nil, wrapErrorf(io.ErrUnexpectedEOF,
					"reading data size of %s at offset %d", def.e, pos)
			}
			return nil, wrapErrorf(err,
				"reading data size of %s at offset %d", def.e, pos)
		}
		headerSize := uint64(idLen + sizeLen)
		elemEnd, ok := elementEnd(pos, headerSize, size)
		if !ok {
			return nil, wrapErrorf(ErrInvalidElementSize,
				"%s at offset %d has a size that overflows the address space", def.e, pos)
		}
		if end >= 0 && uint64(elemEnd) > uint64(end) {
			return nil, wrapErrorf(ErrInvalidElementSize,
				"%s at offset %d extends past Attachments", def.e, pos)
		}
		if size == SizeUnknown {
			if def.t != DataTypeMaster {
				return nil, wrapErrorf(ErrInvalidElementSize,
					"unknown size %s at offset %d", def.e, pos)
			}
		}

		if def.e != ElementAttachedFile {
			// Attachments may only contain AttachedFile elements; skip anything
			// else defensively rather than misinterpreting it as a file.
			if err := skipBytes(r, size); err != nil {
				return nil, wrapErrorf(err, "skipping %s at offset %d", def.e, pos)
			}
			continue
		}

		fileEnd := elemEnd
		if size == SizeUnknown {
			fileEnd = -1
		}
		a, err := scanAttachedFile(r, fileEnd)
		if err != nil {
			return nil, err
		}
		attachments = append(attachments, *a)
	}
}

// scanAttachedFile parses one AttachedFile master starting at the current
// position, which is right after the AttachedFile header.
func scanAttachedFile(r io.ReadSeeker, end int64) (*Attachment, error) {
	vd := &valueDecoder{}
	a := &Attachment{seeker: r}
	var (
		haveUID  bool
		haveName bool
		haveMime bool
		haveData bool
	)

	for {
		pos, err := r.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, wrapErrorf(err, "reading element position")
		}
		if end >= 0 && pos >= end {
			break
		}

		id, idLen, err := vd.readVUInt(r)
		if err != nil {
			if err == io.ErrUnexpectedEOF {
				if end < 0 {
					break
				}
				return nil, wrapErrorf(io.ErrUnexpectedEOF,
					"reading AttachedFile child ID at offset %d", pos)
			}
			return nil, wrapErrorf(err,
				"reading AttachedFile child ID at offset %d", pos)
		}
		def, known := revTable[uint32(id)]
		if !known {
			return nil, wrapErrorf(ErrUnknownElement,
				"scanning element 0x%x at offset %d", id, pos)
		}

		size, sizeLen, err := vd.readDataSize(r)
		if err != nil {
			if err == io.ErrUnexpectedEOF {
				return nil, wrapErrorf(io.ErrUnexpectedEOF,
					"reading data size of %s at offset %d", def.e, pos)
			}
			return nil, wrapErrorf(err,
				"reading data size of %s at offset %d", def.e, pos)
		}
		headerSize := uint64(idLen + sizeLen)
		elemEnd, ok := elementEnd(pos, headerSize, size)
		if !ok {
			return nil, wrapErrorf(ErrInvalidElementSize,
				"%s at offset %d has a size that overflows the address space", def.e, pos)
		}
		if end >= 0 && uint64(elemEnd) > uint64(end) {
			return nil, wrapErrorf(ErrInvalidElementSize,
				"%s at offset %d extends past AttachedFile", def.e, pos)
		}
		if size == SizeUnknown {
			return nil, wrapErrorf(ErrInvalidElementSize,
				"unknown size %s at offset %d", def.e, pos)
		}

		switch def.e {
		case ElementFileUID:
			v, err := vd.readUInt(r, size)
			if err != nil {
				return nil, wrapErrorf(err, "reading FileUID at offset %d", pos)
			}
			a.UID = v.(uint64)
			haveUID = true
		case ElementFileName:
			v, err := vd.readString(r, size)
			if err != nil {
				return nil, wrapErrorf(err, "reading FileName at offset %d", pos)
			}
			a.FileName = v.(string)
			haveName = true
		case ElementFileMimeType:
			v, err := vd.readString(r, size)
			if err != nil {
				return nil, wrapErrorf(err, "reading FileMimeType at offset %d", pos)
			}
			a.MimeType = v.(string)
			haveMime = true
		case ElementFileData:
			dataOffset, err := r.Seek(0, io.SeekCurrent)
			if err != nil {
				return nil, wrapErrorf(err, "recording FileData position")
			}
			a.dataOffset = dataOffset
			a.Size = size
			haveData = true
			if err := skipBytes(r, size); err != nil {
				return nil, wrapErrorf(err, "skipping FileData at offset %d", pos)
			}
		default:
			// FileDescription and any future/unknown children are skipped.
			if err := skipBytes(r, size); err != nil {
				return nil, wrapErrorf(err, "skipping %s at offset %d", def.e, pos)
			}
		}
	}

	if !haveUID {
		return nil, wrapErrorf(ErrMissingRequiredField, "FileUID")
	}
	if !haveName {
		return nil, wrapErrorf(ErrMissingRequiredField, "FileName")
	}
	if !haveMime {
		return nil, wrapErrorf(ErrMissingRequiredField, "FileMimeType")
	}
	if !haveData {
		return nil, wrapErrorf(ErrMissingRequiredField, "FileData")
	}
	return a, nil
}

// skipBytes advances r by n bytes without reading its payload. It must only be
// called with n that stays within the current element, which the caller has
// already validated against its parent's end offset.
func skipBytes(r io.ReadSeeker, n uint64) error {
	if n == 0 {
		return nil
	}
	pos, err := r.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if _, err := r.Seek(pos+int64(n), io.SeekStart); err != nil {
		return err
	}
	return nil
}
