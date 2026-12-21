// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"encoding/json"
	"errors"
	"strconv"
	"time"

	commonv1 "github.com/Work-Fort/Proto/gen/go/workfort/common/v1"
	"github.com/Work-Fort/Proto/wire"
)

// UnmarshalJSON reads Sharkfin watch notifications and numeric-ID messages
// from history and older watch versions.
func (m *Message) UnmarshalJSON(data []byte) error {
	var n commonv1.Notification
	if err := wire.Unmarshal(data, &n); err != nil {
		// The legacy shape matches Message, with seq at the top level. Its
		// numeric ID prevents malformed string-ID notifications falling back.
		type legacy Message
		var old legacy
		if json.Unmarshal(data, &old) == nil && old.ID != 0 {
			*m = Message(old)
			m.action = readAction(data)
			return nil
		}
		// The follower still delivers messages with a missing or unreadable
		// timestamp. Retry without that field, keeping Proto validation elsewhere.
		var fields map[string]json.RawMessage
		var stamp string
		if json.Unmarshal(data, &fields) != nil || json.Unmarshal(fields["sent_at"], &stamp) != nil {
			return err
		}
		if _, parseErr := time.Parse(time.RFC3339Nano, stamp); parseErr == nil {
			return err
		}
		delete(fields, "sent_at")
		rest, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		if err := wire.Unmarshal(rest, &n); err != nil {
			return err
		}
	}
	id, err := strconv.ParseInt(n.GetId(), 10, 64)
	if err != nil {
		return err
	}
	var seq int64
	if v := n.GetMetadata().GetFields()["seq"]; v != nil {
		switch s := v.AsInterface().(type) {
		case float64:
			seq = int64(s)
			if float64(seq) != s {
				return errors.New("invalid notification sequence")
			}
		case string:
			seq, err = strconv.ParseInt(s, 10, 64)
			if err != nil {
				return err
			}
		default:
			return errors.New("invalid notification sequence")
		}
	}
	*m = Message{
		action: readAction(data),
		ID:     id, Seq: seq, Channel: n.GetChannel(), ChannelType: n.GetChannelType(),
		From: n.GetFrom(), FromType: n.GetFromType(), Body: n.GetBody(),
	}
	if ts := n.GetSentAt(); ts != nil {
		m.SentAt = ts.AsTime().Format(time.RFC3339Nano)
	}
	return nil
}
