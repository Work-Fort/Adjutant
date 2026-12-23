// SPDX-License-Identifier: Apache-2.0

// Package protoread decodes the bodies that Adjutant reads from other WorkFort
// services into their generated Proto types, through the wire helpers.
//
// The wire helpers refuse a whole body when a single field has the wrong
// type. A runner must never fail to start because a service sent one odd
// field, so Decode falls back to decoding field by field: a field that does
// not decode is left out and named in the returned list, for the log. Unknown
// fields are ignored, as wire.Unmarshal does.
package protoread

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Decode decodes the JSON object data into m. It returns an error only when
// data is not a JSON object (null and an empty body give an empty message).
// dropped names the fields that had to be left out, as dotted paths such as
// "agent.name" or "roles[2].priority".
func Decode(data []byte, m proto.Message) (dropped []string, err error) {
	proto.Reset(m)
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return nil, nil
	}
	obj, ok := object(data)
	if !ok {
		return nil, errors.New("not a JSON object")
	}
	if fixKeys(obj, m.ProtoReflect().Descriptor()) {
		if b, err := json.Marshal(obj); err == nil {
			data = b
		}
	}
	if wire.Unmarshal(data, m) == nil {
		return nil, nil
	}
	proto.Reset(m)
	decodeObject(obj, m.ProtoReflect(), "", &dropped)
	return dropped, nil
}

// List reads a list answer: a bare JSON array, or the array under the first
// of keys that a JSON object has. The elements stay raw; decode each with
// Decode. ok is false when the body holds no such array.
func List(data []byte, keys ...string) (items []json.RawMessage, ok bool) {
	data = bytes.TrimSpace(data)
	if bytes.HasPrefix(data, []byte("{")) {
		obj, isObj := object(data)
		if !isObj {
			return nil, false
		}
		data = nil
		for _, k := range keys {
			if v, found := obj[k]; found {
				data = bytes.TrimSpace(v)
				break
			}
		}
	}
	if !bytes.HasPrefix(data, []byte("[")) || json.Unmarshal(data, &items) != nil {
		return nil, false
	}
	return items, true
}

// Summary is dropped as one log-friendly string, "" when empty.
func Summary(dropped []string) string {
	if len(dropped) == 0 {
		return ""
	}
	return fmt.Sprintf("%d field(s) did not decode and were ignored: %v", len(dropped), dropped)
}

func object(data []byte) (map[string]json.RawMessage, bool) {
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return nil, false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil {
		return nil, false
	}
	return obj, true
}

// fixKeys renames, in place and at every depth, each key that names a field
// only when case is ignored ("Name" for "name") to the field's proto name, as
// encoding/json matched keys before. It reports whether it changed anything.
func fixKeys(obj map[string]json.RawMessage, md protoreflect.MessageDescriptor) bool {
	changed := false
	fields := md.Fields()
	for k, v := range obj {
		fd := fields.ByJSONName(k)
		if fd == nil {
			fd = fields.ByName(protoreflect.Name(k))
		}
		if fd == nil {
			for i := 0; i < fields.Len(); i++ {
				f := fields.Get(i)
				if strings.EqualFold(k, f.JSONName()) || strings.EqualFold(k, string(f.Name())) {
					fd = f
					break
				}
			}
			if fd == nil {
				continue
			}
			if _, taken := obj[string(fd.Name())]; taken {
				continue
			}
			delete(obj, k)
			obj[string(fd.Name())] = v
			changed = true
		}
		if fd.Kind() != protoreflect.MessageKind || fd.IsMap() || wellKnown(fd.Message()) {
			continue
		}
		if fd.IsList() {
			var items []json.RawMessage
			if json.Unmarshal(v, &items) != nil {
				continue
			}
			sub := false
			for i, it := range items {
				if o, ok := object(it); ok && fixKeys(o, fd.Message()) {
					if b, err := json.Marshal(o); err == nil {
						items[i], sub = b, true
					}
				}
			}
			if sub {
				if b, err := json.Marshal(items); err == nil {
					obj[string(fd.Name())], changed = b, true
				}
			}
			continue
		}
		if o, ok := object(v); ok && fixKeys(o, fd.Message()) {
			if b, err := json.Marshal(o); err == nil {
				obj[string(fd.Name())], changed = b, true
			}
		}
	}
	return changed
}

// decodeObject decodes obj into msg one known key at a time.
func decodeObject(obj map[string]json.RawMessage, msg protoreflect.Message, path string, dropped *[]string) {
	fields := msg.Descriptor().Fields()
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fd := fields.ByJSONName(k)
		if fd == nil {
			fd = fields.ByName(protoreflect.Name(k))
		}
		if fd == nil {
			continue // unknown: ignored
		}
		v := obj[k]
		if decodeField(msg, k, v) {
			continue
		}
		p := path + k
		switch {
		case fd.IsList() && fd.Kind() == protoreflect.MessageKind && !wellKnown(fd.Message()):
			var items []json.RawMessage
			if json.Unmarshal(v, &items) == nil {
				decodeList(items, msg.Mutable(fd).List(), p, dropped)
				continue
			}
		case !fd.IsList() && !fd.IsMap() && fd.Kind() == protoreflect.MessageKind && !wellKnown(fd.Message()):
			if sub, ok := object(v); ok {
				decodeObject(sub, msg.Mutable(fd).Message(), p+".", dropped)
				continue
			}
		}
		*dropped = append(*dropped, p)
	}
}

// decodeField decodes the single key k into msg, merging it on success.
func decodeField(msg protoreflect.Message, k string, v json.RawMessage) bool {
	b, err := json.Marshal(map[string]json.RawMessage{k: v})
	if err != nil {
		return false
	}
	tmp := msg.New().Interface()
	if wire.Unmarshal(b, tmp) != nil {
		return false
	}
	proto.Merge(msg.Interface(), tmp)
	return true
}

// decodeList keeps the elements that decode; one that does not is left out
// whole, so that a half-read entry (a tool binding without its credential
// source, say) never takes effect.
func decodeList(items []json.RawMessage, list protoreflect.List, path string, dropped *[]string) {
	for i, it := range items {
		el := list.NewElement()
		if wire.Unmarshal(it, el.Message().Interface()) != nil {
			*dropped = append(*dropped, fmt.Sprintf("%s[%d]", path, i))
			continue
		}
		list.Append(el)
	}
}

// wellKnown reports google.protobuf types, which have their own JSON form
// (Timestamp is a string, Struct any object): they are kept or dropped whole.
func wellKnown(md protoreflect.MessageDescriptor) bool {
	return md.ParentFile().Package() == "google.protobuf"
}
