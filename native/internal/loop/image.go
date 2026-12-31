// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/Work-Fort/Adjutant/native/internal/llm"
	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

const (
	// maxImageBytes is 5 MiB as base64, the lowest limit per image among the
	// Anthropic endpoints.
	maxImageBytes = 5 << 20 / 4 * 3
	// An image costs tokens by its dimensions, not its bytes. These are a usual
	// screenshot and the most that a current model takes, for estimates until
	// the provider reports the real number.
	imageTokens      = 1600
	imageTokensUpper = 5000

	maxImageErrorBytes = 500
	imageRejectedNote  = "[The image was removed: the provider refused the request with it (%s). If the model has no image input, do not open images again: say that you cannot see them. Otherwise convert or shrink the image and open it again.]"
	imageOmittedNote   = "[The image is not shown here. If it still matters, name its path in the summary so that it can be opened again.]"
)

// viewImage returns the result of a view_image call, with the image if path
// holds one.
func viewImage(ctx context.Context, read fileReader, path string) llm.Message {
	img, err := readImage(ctx, read, path)
	if err != nil {
		return llm.Message{Content: "error: " + err.Error()}
	}
	return llm.Message{
		Content: fmt.Sprintf("Opened %s (%s, %d bytes).", path, img.MediaType, len(img.Data)),
		Images:  []llm.Image{img},
	}
}

// fileReader is ToolBackend.ReadFile.
type fileReader func(ctx context.Context, path string, max int64) ([]byte, error)

// localFile reads files beside the runner, as the tool identity through a
// spawn.Tool helper: the runner never opens a path a tool supplies (design
// wi_b3fc4cb1 §4).
func localFile(workspace string) fileReader {
	return func(ctx context.Context, path string, max int64) ([]byte, error) {
		file := path
		if !filepath.IsAbs(file) {
			file = filepath.Join(workspace, file)
		}
		data, err := spawn.ReadFile(ctx, workspace, file, max)
		if errors.Is(err, spawn.ErrNotRegular) { // opening a pipe would block
			return nil, fmt.Errorf("%s is not a regular file", path)
		}
		return data, err
	}
}

func readImage(ctx context.Context, read fileReader, path string) (llm.Image, error) {
	if strings.TrimSpace(path) == "" {
		return llm.Image{}, errors.New("path must not be empty")
	}
	data, err := read(ctx, path, maxImageBytes)
	if err != nil {
		return llm.Image{}, err
	}
	mediaType := http.DetectContentType(data) // the file name can be wrong
	switch mediaType {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		return llm.Image{}, fmt.Errorf("%s is not a PNG, JPEG, WebP or GIF image (detected %s)", path, mediaType)
	}
	if len(data) > maxImageBytes {
		return llm.Image{}, fmt.Errorf("%s has more than %d bytes, the limit for an image; shrink it first", path, maxImageBytes)
	}
	return llm.Image{Name: path, MediaType: mediaType, Data: data}, nil
}

// complete sends req. If the provider rejects it and it has images,
// it is sent once more without them. If that works, the images were the reason,
// and they leave the history too: each later request would fail the same way.
//
// A request that may compact the history on the server is never resent as
// built: rebuild (required for such a request) refreshes authorization and
// builds it again from the history first; its error sends nothing more.
func (r *Runner) complete(ctx context.Context, summary bool, rebuild func() (llm.ChatRequest, error), req llm.ChatRequest) (llm.ChatResponse, error) {
	resp, err := r.completeOnce(ctx, summary, req)
	if !errors.Is(err, llm.ErrRequestRejected) || !llm.HasImages(req.Messages) {
		return resp, err
	}
	if req.ServerCompactTrigger > 0 {
		if rebuild == nil {
			return resp, err
		}
		fresh, rebuildErr := rebuild()
		if rebuildErr != nil {
			return llm.ChatResponse{}, rebuildErr
		}
		if !llm.HasImages(fresh.Messages) {
			// A revocation discarded the images with the history: resend
			// nothing here, the caller sends the next request itself.
			return resp, err
		}
		req = fresh
	}
	reason := truncateHeadTail(err.Error(), maxImageErrorBytes, " [...] ")
	note := fmt.Sprintf(imageRejectedNote, reason)
	req.Messages = llm.DropImages(req.Messages, note)
	r.workerEvent("image_retry")
	retried, retryErr := r.completeOnce(ctx, summary, req)
	if retryErr != nil {
		if errors.Is(retryErr, llm.ErrRequestRejected) {
			return resp, err // not because of the images
		}
		return retried, retryErr
	}
	log.Printf("adjutant-native: removed images from the conversation, the provider refused them: %s", reason)
	if n := r.measured.messages; n > 0 && (n > len(r.history) || llm.HasImages(r.history[:n])) {
		r.resetPromptUsage()
	}
	r.history = llm.DropImages(r.history, note)
	return retried, nil
}
