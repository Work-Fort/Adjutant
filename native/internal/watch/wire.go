// SPDX-License-Identifier: Apache-2.0

package watch

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
)

// wireInt is an integer that Sharkfin sends as a JSON number or as a decimal
// string.
type wireInt int64

func (i *wireInt) UnmarshalJSON(data []byte) error {
	s := string(bytes.Trim(bytes.TrimSpace(data), `"`))
	if s == "" || s == "null" {
		*i = 0
		return nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*i = wireInt(n)
		return nil
	}
	// Numbers in metadata can be written as floats (7.0).
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f != float64(int64(f)) {
		return errors.New("not an integer")
	}
	*i = wireInt(f)
	return nil
}

// UnmarshalJSON reads a message as `sharkfin history` prints it, and both
// formats of `sharkfin watch --format json`, which prints the server's frame
// as it is: since Sharkfin v0.82.0 a workfort.common.v1.Notification, with a
// string id and with seq in metadata.
func (m *Message) UnmarshalJSON(data []byte) error {
	var w struct {
		ID          wireInt `json:"id"`
		Seq         wireInt `json:"seq"`
		Channel     string  `json:"channel"`
		ChannelType string  `json:"channel_type"`
		From        string  `json:"from"`
		FromType    string  `json:"from_type"`
		Body        string  `json:"body"`
		SentAt      string  `json:"sent_at"`
		Metadata    struct {
			Seq wireInt `json:"seq"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	if w.Seq == 0 {
		w.Seq = w.Metadata.Seq
	}
	*m = Message{
		ID: int64(w.ID), Seq: int64(w.Seq), Channel: w.Channel, ChannelType: w.ChannelType,
		From: w.From, FromType: w.FromType, Body: w.Body, SentAt: w.SentAt,
	}
	return nil
}
