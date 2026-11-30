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

package ebml

import (
	"bytes"
	"errors"
	"io"
	"reflect"
)

// ErrUnknownElement means that a decoded element is not known.
var ErrUnknownElement = errors.New("unknown element")

// ErrIndefiniteType means that a marshal/unmarshal destination type is not valid.
var ErrIndefiniteType = errors.New("marshal/unmarshal to indefinite type")

// ErrIncompatibleType means that an element is not convertible to a corresponding struct field.
var ErrIncompatibleType = errors.New("marshal/unmarshal to incompatible type")

// ErrInvalidElementSize means that an element has inconsistent size. e.g. element size is larger than its parent element size.
var ErrInvalidElementSize = errors.New("invalid element size")

// ErrIndefiniteUnknownElement means that an unknown element has an unknown
// (indefinite) data size and therefore cannot be captured losslessly inside a
// fixed-length Master element.
var ErrIndefiniteUnknownElement = errors.New("unknown element has indefinite size")

// ErrReadStopped is returned if unmarshaler finished to read element which has stop tag.
var ErrReadStopped = errors.New("read stopped")

// unknownElementType is the reflect.Type of the slice field which captures
// unknown elements for lossless round-trip (`ebml:",unknown"`).
var unknownElementType = reflect.TypeOf([]UnknownElement{})

// Unmarshal EBML stream.
func Unmarshal(r io.Reader, val interface{}, opts ...UnmarshalOption) error {
	options := &UnmarshalOptions{}
	for _, o := range opts {
		if err := o(options); err != nil {
			return err
		}
	}

	vo := reflect.ValueOf(val)
	if !vo.IsValid() {
		return wrapErrorf(ErrIndefiniteType, "unmarshalling to %T", val)
	}
	if vo.Kind() != reflect.Ptr {
		return wrapErrorf(ErrIncompatibleType, "unmarshalling to %T", val)
	}

	vd := &valueDecoder{}

	voe := vo.Elem()
	for {
		if _, err := vd.readElement(r, SizeUnknown, voe, 0, 0, nil, options); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func (vd *valueDecoder) readElement(r0 io.Reader, n int64, vo reflect.Value, depth int, pos uint64, parent *Element, options *UnmarshalOptions) (io.Reader, error) {
	pos0 := pos
	var r rollbackReader
	if options.ignoreUnknown {
		r = &rollbackReaderImpl{}
	} else {
		r = &rollbackReaderNop{}
	}
	if n != SizeUnknown {
		r.Set(io.LimitReader(r0, n))
	} else {
		r.Set(r0)
	}

	var mapOut bool
	type fieldDef struct {
		v     reflect.Value
		index int
		stop  bool
	}
	fieldMap := make(map[ElementType]fieldDef)
	// unknownHolder is the `ebml:",unknown"` []UnknownElement field, if any.
	// Its presence switches unknown-element handling from strict/ignore
	// semantics to lossless capture.
	var unknownHolder reflect.Value
	switch vo.Kind() {
	case reflect.Struct:
		for i := 0; i < vo.NumField(); i++ {
			f := fieldDef{
				v: vo.Field(i),
			}
			var name string
			var unknown bool
			if n, ok := vo.Type().Field(i).Tag.Lookup("ebml"); ok {
				t, err := parseTag(n)
				if err != nil {
					return nil, err
				}
				name = t.name
				f.stop = t.stop
				unknown = t.unknown
			}
			if unknown {
				if f.v.Type() != unknownElementType {
					return nil, wrapErrorf(
						ErrIncompatibleType,
						"unmarshalling unknown elements into %s: field must be %s",
						f.v.Type(), unknownElementType,
					)
				}
				unknownHolder = f.v
				continue
			}
			if name == "" {
				name = vo.Type().Field(i).Name
			}
			t, err := ElementTypeFromString(name)
			if err != nil {
				return nil, err
			}
			f.index = i
			fieldMap[t] = f
		}
	case reflect.Map:
		mapOut = true
	}

	// pendingUnknowns accumulates unknown elements encountered since the last
	// known sibling. When the next known sibling starts, they are anchored
	// before it; anything left at the Master end is anchored after the last
	// sibling.
	var pendingUnknowns []UnknownElement
	flushUnknowns := func(beforeField int) {
		if !unknownHolder.IsValid() || len(pendingUnknowns) == 0 {
			pendingUnknowns = nil
			return
		}
		for i := range pendingUnknowns {
			pendingUnknowns[i].beforeField = beforeField
		}
		unknownHolder.Set(reflect.AppendSlice(unknownHolder, reflect.ValueOf(pendingUnknowns)))
		pendingUnknowns = nil
	}

	for {
		r.Reset()

		var headerSize uint64
		e, idBytes, idLen, err := vd.readRawVUInt(r)
		headerSize += uint64(idLen)
		if err != nil {
			if idLen == 0 && err == io.ErrUnexpectedEOF {
				if vo.Kind() == reflect.Struct {
					flushUnknowns(vo.NumField())
				}
				return nil, io.EOF
			}
			if options.ignoreUnknown {
				return nil, nil
			}
			return nil, err
		}
		v, ok := revTable[uint32(e)]
		if !ok {
			if unknownHolder.IsValid() {
				ue, uerr := readUnknownElement(vd, r, idBytes, n, pos, pos0)
				if uerr != nil {
					return nil, uerr
				}
				pendingUnknowns = append(pendingUnknowns, ue)
				pos += ue.TotalSize()
				continue
			}
			if options.ignoreUnknown {
				r.RollbackTo(1)
				pos++
				continue
			}
			return nil, wrapErrorf(ErrUnknownElement, "unmarshalling element 0x%x", e)
		}

		size, sizeLen, err := vd.readDataSize(r)
		headerSize += uint64(sizeLen)

		// An unknown-size element has no declared bound to validate; it is
		// either handled by the streaming Master early-return below or read
		// until the parent limit.
		if size != SizeUnknown && n != SizeUnknown && pos+headerSize+size > pos0+uint64(n) {
			err = ErrInvalidElementSize
		}

		if err != nil {
			if options.ignoreUnknown {
				r.RollbackTo(1)
				pos++
				continue
			}
			return nil, err
		}

		var vnext reflect.Value
		var stopHere bool
		if vn, ok := fieldMap[v.e]; ok {
			if !mapOut {
				vnext = vn.v
			}
			stopHere = vn.stop
			// Unknown siblings read before this field must be written back
			// before it.
			flushUnknowns(vn.index)
		}

		var chanSend reflect.Value
		var elem *Element
		if len(options.hooks) > 0 && vnext.IsValid() {
			elem = &Element{
				Name:     v.e.String(),
				Type:     v.e,
				Position: pos,
				Size:     size,
				Parent:   parent,
			}
		}
		if vnext.Kind() == reflect.Chan {
			chanSend = vnext
			vnext = reflect.New(vnext.Type().Elem()).Elem()
		}

		switch v.t {
		case DataTypeMaster:
			if v.top && depth > 1 {
				b := bytes.Join([][]byte{table[v.e].b, encodeDataSize(size, uint64(sizeLen))}, []byte{})
				return bytes.NewBuffer(b), io.EOF
			}
			var vn reflect.Value
			if mapOut {
				vnext = reflect.ValueOf(make(map[string]interface{}))
				vn = vnext
			} else {
				if vnext.IsValid() && vnext.CanSet() {
					switch vnext.Kind() {
					case reflect.Ptr:
						vnext.Set(reflect.New(vnext.Type().Elem()))
						vn = vnext.Elem()
					case reflect.Slice:
						vnext.Set(reflect.Append(vnext, reflect.New(vnext.Type().Elem()).Elem()))
						vn = vnext.Index(vnext.Len() - 1)
					default:
						vn = vnext
					}
				}
			}
			if elem != nil {
				elem.Value = vn.Interface()
			}
			r0, err := vd.readElement(r, int64(size), vn, depth+1, pos+headerSize, elem, options)
			if err != nil && err != io.EOF {
				return r0, err
			}
			if r0 != nil {
				r.Set(io.MultiReader(r0, r.Get()))
			}
		default:
			val, err := vd.decode(v.t, r, size)
			if err != nil {
				if options.ignoreUnknown {
					r.RollbackTo(1)
					pos++
					continue
				}
				return nil, err
			}
			vr := reflect.ValueOf(val)
			if mapOut {
				vnext = vr
			} else {
				if vnext.IsValid() && vnext.CanSet() {
					switch {
					case vr.Type() == vnext.Type():
						vnext.Set(vr)
					case isConvertible(vr.Type(), vnext.Type()):
						vnext.Set(vr.Convert(vnext.Type()))
					case vnext.Kind() == reflect.Slice:
						t := vnext.Type().Elem()
						switch {
						case vr.Type() == t:
							vnext.Set(reflect.Append(vnext, vr))
						case isConvertible(vr.Type(), t):
							vnext.Set(reflect.Append(vnext, vr.Convert(t)))
						default:
							return nil, wrapErrorf(
								ErrIncompatibleType, "unmarshalling %s to %s", vnext.Type(), vr.Type(),
							)
						}
					default:
						return nil, wrapErrorf(
							ErrIncompatibleType, "unmarshalling %s to %s", vnext.Type(), vr.Type(),
						)
					}
				}
			}
			if elem != nil {
				elem.Value = vr.Interface()
			}
		}
		if mapOut {
			t := vo.Type()
			if vo.IsNil() && t.Kind() == reflect.Map {
				vo.Set(reflect.MakeMap(t))
			}
			key := reflect.ValueOf(v.e.String())
			if e := vo.MapIndex(key); e.IsValid() {
				switch {
				case e.Elem().Kind() == reflect.Slice && v.t != DataTypeBinary:
					vnext = reflect.Append(e.Elem(), vnext)
				default:
					vnext = reflect.ValueOf([]interface{}{
						e.Elem().Interface(),
						vnext.Interface()},
					)
				}
			}
			vo.SetMapIndex(key, vnext)
		}
		if chanSend.IsValid() {
			chanSend.Send(vnext)
		}
		if elem != nil {
			for _, hook := range options.hooks {
				hook(elem)
			}
		}

		pos += headerSize + size
		if stopHere {
			if vo.Kind() == reflect.Struct {
				flushUnknowns(vo.NumField())
			}
			return nil, ErrReadStopped
		}
	}
}

// readUnknownElement reads one unknown element verbatim. The Element ID has
// already been read into idBytes. It validates the data-size VINT and the
// declared bounds against the enclosing Master so that a corrupt element can
// never swallow following siblings; no byte scanning is performed.
func readUnknownElement(vd *valueDecoder, r io.Reader, idBytes []byte, parentSize int64, pos, pos0 uint64) (UnknownElement, error) {
	ue := UnknownElement{ID: idBytes}

	size, sizeBytes, _, err := vd.readRawVUInt(r)
	if err != nil {
		return UnknownElement{}, wrapErrorf(err, "reading unknown element 0x%x size", decodeVIntValue(idBytes))
	}
	ue.SizeHeader = sizeBytes
	headerSize := uint64(len(idBytes) + len(sizeBytes))

	// Indefinite size cannot be preserved inside a fixed-length Master.
	if isUnknownSizeVINT(sizeBytes) {
		return UnknownElement{}, wrapErrorf(
			ErrIndefiniteUnknownElement,
			"unmarshalling unknown element 0x%x", decodeVIntValue(idBytes),
		)
	}
	// Reject elements that extend past the enclosing Master boundary.
	if parentSize != SizeUnknown && pos+headerSize+size > pos0+uint64(parentSize) {
		return UnknownElement{}, wrapErrorf(
			ErrInvalidElementSize,
			"unknown element 0x%x size %d exceeds parent boundary",
			decodeVIntValue(idBytes), size,
		)
	}

	// Read exactly the declared payload; truncation is an explicit error
	// rather than a best-effort scan.
	payload, err := vd.readBinary(r, size)
	if err != nil {
		return UnknownElement{}, wrapErrorf(err, "reading unknown element 0x%x payload", decodeVIntValue(idBytes))
	}
	ue.Payload = payload.([]byte)
	return ue, nil
}

// UnmarshalOption configures a UnmarshalOptions struct.
type UnmarshalOption func(*UnmarshalOptions) error

// UnmarshalOptions stores options for unmarshalling.
type UnmarshalOptions struct {
	hooks         []func(elem *Element)
	ignoreUnknown bool
}

// WithElementReadHooks returns an UnmarshalOption which registers element hooks.
func WithElementReadHooks(hooks ...func(*Element)) UnmarshalOption {
	return func(opts *UnmarshalOptions) error {
		opts.hooks = hooks
		return nil
	}
}

// WithIgnoreUnknown returns an UnmarshalOption which makes Unmarshal ignoring unknown element with static length.
func WithIgnoreUnknown(ignore bool) UnmarshalOption {
	return func(opts *UnmarshalOptions) error {
		opts.ignoreUnknown = ignore
		return nil
	}
}
