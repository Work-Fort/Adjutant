// SPDX-License-Identifier: Apache-2.0

package loop_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/anthropic"
	"github.com/Work-Fort/Adjutant/native/internal/config"
	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/loop"
)

func pngData(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// api is how one harness answers on the wire.
type api struct {
	harness string
	client  func(t *testing.T, url string) loop.Completer
	call    func(name, args string) string // body of an answer with a tool call
	text    func(text string) string       // body of an answer with text
	stream  bool                           // the bodies are event streams
	// image is the JSON around the base64 data in a request with the image.
	image string
}

func sse(events ...string) string {
	var b strings.Builder
	for _, ev := range events {
		var head struct{ Type string }
		_ = json.Unmarshal([]byte(ev), &head)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", head.Type, ev)
	}
	return b.String()
}

var apis = []api{
	{
		harness: config.HarnessOpenAILoop,
		client: func(t *testing.T, url string) loop.Completer {
			c, err := llm.NewClient(url, "", config.TLSConfig{})
			if err != nil {
				t.Fatal(err)
			}
			c.SetRetryPolicy(llm.RetryPolicy{})
			return c
		},
		call: func(name, args string) string {
			return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, name, args)
		},
		text: func(text string) string {
			return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q}}]}`, text)
		},
		image: `{"role":"user","content":[{"type":"text","text":"[Opened with view_image: shot.png]"},{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}`,
	},
	{
		harness: config.HarnessResponsesLoop,
		client: func(t *testing.T, url string) loop.Completer {
			c, err := llm.NewResponsesClient(llm.ResponsesOptions{BaseURL: url})
			if err != nil {
				t.Fatal(err)
			}
			return c
		},
		call: func(name, args string) string {
			return fmt.Sprintf(`{"status":"completed","output":[{"type":"function_call","call_id":"c1","name":%q,"arguments":%q}]}`, name, args)
		},
		text: func(text string) string {
			return fmt.Sprintf(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}]}`, text)
		},
		image: `{"type":"input_image","image_url":"data:image/png;base64,%s","detail":"auto"}]}`,
	},
	{
		harness: config.HarnessAnthropicLoop,
		client: func(t *testing.T, url string) loop.Completer {
			c, err := anthropic.NewClient(anthropic.Options{BaseURL: url, PromptCache: true})
			if err != nil {
				t.Fatal(err)
			}
			return c
		},
		call: func(name, args string) string {
			return sse(`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
				fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"c1","name":%q,"input":{}}}`, name),
				fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":%q}}`, args),
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}`, `{"type":"message_stop"}`)
		},
		text: func(text string) string {
			return sse(`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, text),
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`, `{"type":"message_stop"}`)
		},
		stream: true,
		image:  `{"source":{"data":"%s","media_type":"image/png","type":"base64"},"type":"image"}`,
	},
}

// answer is one scripted answer; status 0 is 200.
type answer struct {
	status int
	body   string
}

// startRunner returns a runner with shot.png in its workspace, against a server
// that gives the answers in turn, and the bodies of the requests.
func startRunner(t *testing.T, a api, answers ...answer) (*loop.Runner, *[]string) {
	t.Helper()
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		if len(bodies) > len(answers) {
			t.Errorf("unexpected request %d", len(bodies))
			w.WriteHeader(http.StatusTeapot)
			return
		}
		ans := answers[len(bodies)-1]
		w.Header().Set("Content-Type", "application/json")
		if a.stream && ans.status == 0 {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		if ans.status != 0 {
			w.WriteHeader(ans.status)
		}
		_, _ = io.WriteString(w, ans.body)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "shot.png"), pngData(t), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Workspace: dir, Harness: a.harness, MaxTurns: 5, ContextWindow: 200000, CompactThreshold: 0.9}
	return loop.NewRunner(a.client(t, srv.URL), "m", "sys", cfg, nil, nil), &bodies
}

func TestViewImageIsSentToTheModel(t *testing.T) {
	for _, a := range apis {
		t.Run(a.harness, func(t *testing.T) {
			r, bodies := startRunner(t, a,
				answer{body: a.call("view_image", `{"path":"shot.png"}`)},
				answer{body: a.text("a red button")},
				answer{body: a.text("ok")})
			out, err := r.HandleBurst(context.Background(), "look")
			if err != nil || out != "a red button" {
				t.Fatalf("out=%q err=%v", out, err)
			}
			if _, err := r.HandleBurst(context.Background(), "thanks"); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf(a.image, base64.StdEncoding.EncodeToString(pngData(t)))
			for i, body := range (*bodies)[1:] { // also still there on the next turn
				if strings.Count(body, want) != 1 {
					t.Errorf("request %d does not have the image once:\n%s", i+2, body)
				}
			}
		})
	}
}

func TestImageRefusedByProvider(t *testing.T) {
	refusals := map[string]answer{
		"400": {http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"unknown variant image_url, expected text"}}`},
		"404": {http.StatusNotFound, `{"error":{"message":"No endpoints found that support image input"}}`},
	}
	for _, a := range apis {
		for name, refusal := range refusals {
			t.Run(a.harness+"/"+name, func(t *testing.T) {
				r, bodies := startRunner(t, a,
					answer{body: a.call("view_image", `{"path":"shot.png"}`)},
					refusal,
					answer{body: a.text("I cannot see images")},
					answer{body: a.text("ok")})
				out, err := r.HandleBurst(context.Background(), "look")
				if err != nil || out != "I cannot see images" {
					t.Fatalf("out=%q err=%v", out, err)
				}
				if _, err := r.HandleBurst(context.Background(), "thanks"); err != nil {
					t.Fatal(err)
				}
				data := base64.StdEncoding.EncodeToString(pngData(t))
				for i, body := range (*bodies)[2:] {
					if strings.Contains(body, data) || !strings.Contains(body, "The image was removed") {
						t.Errorf("request %d: want the note instead of the image:\n%s", i+3, body)
					}
				}
			})
		}
	}
}

// llama.cpp and Ollama answer with a 500, which is otherwise not tried again.
func TestImageRefusedWithServerError(t *testing.T) {
	a := apis[0]
	r, _ := startRunner(t, a,
		answer{body: a.call("view_image", `{"path":"shot.png"}`)},
		answer{http.StatusInternalServerError, `{"error":{"code":500,"message":"image input is not supported - hint: provide the mmproj"}}`},
		answer{body: a.text("blind")})
	if out, err := r.HandleBurst(context.Background(), "look"); err != nil || out != "blind" {
		t.Fatalf("out=%q err=%v", out, err)
	}
}

// An error that has nothing to do with the images is reported, and they stay.
func TestOtherErrorKeepsImages(t *testing.T) {
	a := apis[0]
	bad := answer{http.StatusBadRequest, `{"error":{"message":"unknown model"}}`}
	r, _ := startRunner(t, a, answer{body: a.call("view_image", `{"path":"shot.png"}`)}, bad, bad)
	_, err := r.HandleBurst(context.Background(), "look")
	if err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("err=%v", err)
	}
	if !llm.HasImages(r.History()) {
		t.Error("the image was removed")
	}
}

func TestCompactionWithImages(t *testing.T) {
	data := base64.StdEncoding.EncodeToString(pngData(t))
	overflow := answer{http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"prompt is too long: context window"}}`}
	for _, a := range apis {
		t.Run(a.harness+"/seen", func(t *testing.T) {
			r, bodies := startRunner(t, a,
				answer{body: a.call("view_image", `{"path":"shot.png"}`)},
				answer{body: a.text("a red button")},
				answer{body: a.text("summary")},
				answer{body: a.text("ok")})
			if _, err := r.HandleBurst(context.Background(), "look"); err != nil {
				t.Fatal(err)
			}
			if err := r.Compact(context.Background()); err != nil {
				t.Fatal(err)
			}
			// responses-loop repeats what the model has seen unchanged.
			if got, want := strings.Contains((*bodies)[2], data), a.harness == config.HarnessResponsesLoop; got != want {
				t.Errorf("image in the compaction request: %v, want %v", got, want)
			}
			if _, err := r.HandleBurst(context.Background(), "next"); err != nil {
				t.Fatal(err)
			}
			if strings.Contains((*bodies)[3], data) {
				t.Error("the image is still there after compaction")
			}
		})
		t.Run(a.harness+"/overflow", func(t *testing.T) {
			r, bodies := startRunner(t, a,
				answer{body: a.call("view_image", `{"path":"shot.png"}`)},
				overflow,
				answer{body: a.text("summary")},
				answer{body: a.text("ok")})
			if out, err := r.HandleBurst(context.Background(), "look"); err != nil || out != "ok" {
				t.Fatalf("out=%q err=%v", out, err)
			}
			if strings.Contains((*bodies)[2], data) || !strings.Contains((*bodies)[2], "The image is not shown here") {
				t.Errorf("want the note instead of the image:\n%s", (*bodies)[2])
			}
		})
	}
}

func TestViewImageErrors(t *testing.T) {
	a := apis[0]
	for name, want := range map[string]string{
		"missing.png": "no such file",
		"notes.png":   "not a PNG, JPEG, WebP or GIF image",
		"big.png":     "shrink it first",
		"pipe.png":    "not a regular file",
		"dir.png":     "not a regular file",
		"link.png":    "symlink",
		"":            "path must not be empty",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := name
			if name != "" {
				path = filepath.Join(dir, name)
			}
			switch name {
			case "notes.png":
				_ = os.WriteFile(path, []byte("secret text"), 0o600)
			case "big.png":
				_ = os.WriteFile(path, append(pngData(t), make([]byte, 5<<20)...), 0o600)
			case "pipe.png":
				if err := syscall.Mkfifo(path, 0o600); err != nil {
					t.Skip(err)
				}
			case "dir.png":
				_ = os.Mkdir(path, 0o700)
			case "link.png": // read by the spawn.Tool helper, which never follows it
				target := filepath.Join(dir, "real.png")
				_ = os.WriteFile(target, pngData(t), 0o600)
				_ = os.Symlink(target, path)
			}
			args, _ := json.Marshal(map[string]string{"path": path})
			r, _ := startRunner(t, a, answer{body: a.call("view_image", string(args))}, answer{body: a.text("ok")})
			if _, err := r.HandleBurst(context.Background(), "look"); err != nil {
				t.Fatal(err)
			}
			result := r.History()[3]
			if result.Role != "tool" || !strings.Contains(result.Content, want) || len(result.Images) > 0 || strings.Contains(result.Content, "secret") {
				t.Errorf("result = %+v, want an error with %q", result, want)
			}
		})
	}
}

// With several calls in one answer, all results come before the images.
func TestChatImagesFollowAllToolResults(t *testing.T) {
	var body struct{ Messages []json.RawMessage }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, apis[0].text("ok"))
	}))
	defer srv.Close()
	img := func(name string) []llm.Image {
		return []llm.Image{{Name: name, MediaType: "image/png", Data: []byte("x")}}
	}
	_, err := apis[0].client(t, srv.URL).Complete(context.Background(), llm.ChatRequest{Model: "m", Messages: []llm.Message{
		{Role: "user", Content: "look"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "1"}, {ID: "2"}}},
		{Role: "tool", ToolCallID: "1", Content: "a", Images: img("a.png")},
		{Role: "tool", ToolCallID: "2", Content: "b", Images: img("b.png")},
		{Role: "user", Content: "steer"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var roles []string
	for _, raw := range body.Messages {
		var m struct{ Role string }
		_ = json.Unmarshal(raw, &m)
		roles = append(roles, m.Role)
	}
	if got := strings.Join(roles, " "); got != "user assistant tool tool user user" {
		t.Fatalf("roles: %s", got)
	}
	if s := string(body.Messages[4]); !strings.Contains(s, "a.png, b.png") || strings.Count(s, "image_url\":{") != 2 {
		t.Errorf("image message: %s", s)
	}
}
