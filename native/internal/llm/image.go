// SPDX-License-Identifier: Apache-2.0

package llm

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// ErrRequestRejected marks an error that can come from an image in the request:
// the provider refused what was sent, not the credentials, the size or the rate.
var ErrRequestRejected = errors.New("provider rejected the request")

// Image is an image that the model sees together with a message.
type Image struct {
	Name      string // shown to the model
	MediaType string // image/png, image/jpeg, image/webp or image/gif
	Data      []byte
}

// Base64 returns the image data as standard base64.
func (i Image) Base64() string {
	return base64.StdEncoding.EncodeToString(i.Data)
}

func (i Image) dataURL() string {
	return "data:" + i.MediaType + ";base64," + i.Base64()
}

type chatContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *chatImageURL `json:"image_url,omitempty"`
}

type chatImageURL struct {
	URL string `json:"url"`
}

// MarshalJSON writes the Chat Completions form: plain text, or a list of parts
// if the message has images. A tool message always has content, even if it is
// empty: the API requires it there.
func (m Message) MarshalJSON() ([]byte, error) {
	type plain Message
	if len(m.Images) == 0 {
		if m.Role == "tool" && m.Content == "" {
			return json.Marshal(struct {
				plain
				Content string `json:"content"`
			}{plain: plain(m)})
		}
		return json.Marshal(plain(m))
	}
	parts := []chatContentPart{}
	if m.Content != "" {
		parts = append(parts, chatContentPart{Type: "text", Text: m.Content})
	}
	for _, img := range m.Images {
		parts = append(parts, chatContentPart{Type: "image_url", ImageURL: &chatImageURL{URL: img.dataURL()}})
	}
	return json.Marshal(struct {
		plain
		Content []chatContentPart `json:"content"`
	}{plain(m), parts})
}

// moveToolImages returns msgs with the images of tool results in a user message
// after them: Chat Completions allows only text in a tool message. msgs is not
// changed.
func moveToolImages(msgs []Message) []Message {
	if !HasImages(msgs) {
		return msgs
	}
	out := make([]Message, 0, len(msgs)+1)
	var pending []Image
	flush := func() {
		if len(pending) == 0 {
			return
		}
		names := make([]string, len(pending))
		for i, img := range pending {
			names[i] = img.Name
		}
		out = append(out, Message{
			Role:    "user",
			Content: "[Opened with view_image: " + strings.Join(names, ", ") + "]",
			Images:  pending,
		})
		pending = nil
	}
	for _, m := range msgs {
		if m.Role == "tool" {
			pending = append(pending, m.Images...)
			m.Images = nil
		} else {
			flush() // only after the last result: they must follow their calls directly
		}
		out = append(out, m)
	}
	flush()
	return out
}

// HasImages reports whether a message in msgs has an image.
func HasImages(msgs []Message) bool {
	for _, m := range msgs {
		if len(m.Images) > 0 {
			return true
		}
	}
	return false
}

// DropImages returns a copy of msgs in which note replaces the images.
func DropImages(msgs []Message, note string) []Message {
	out := make([]Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		if len(out[i].Images) > 0 {
			out[i].Images = nil
			out[i].Content += "\n" + note
		}
	}
	return out
}

// rejected reports whether the provider may have refused the request for its
// content. Not every endpoint answers an image it cannot use with a 4xx:
// llama.cpp and Ollama send a 500, and errors inside a stream have no status.
func (e *providerError) rejected() bool {
	if e.retryable() || e.Is(ErrUnauthorized) || e.Is(ErrNoCredit) {
		return false
	}
	if e.status >= 400 && e.status < 500 {
		return e.status != http.StatusRequestTimeout
	}
	lower := strings.ToLower(e.code + " " + e.message)
	for _, word := range []string{"image", "vision", "multimodal", "mmproj"} {
		if strings.Contains(lower, word) {
			return true
		}
	}
	return false
}
