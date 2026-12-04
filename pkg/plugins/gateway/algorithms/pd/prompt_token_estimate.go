/*
Copyright 2026 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package pd

import (
	"bytes"
	"unsafe"

	"github.com/tidwall/gjson"
	"github.com/vllm-project/aibrix/pkg/utils"
)

const (
	// bytesPerTokenEstimate is the prompt-size heuristic used when the router
	// has no token count for the request: one token per four bytes of request
	// body, the same estimate the vLLM PD proxy examples use.
	bytesPerTokenEstimate = 4

	// DefaultTokenLoadImageTokens is the default per-image surcharge for the
	// token_load body estimate. Media payload bytes are excluded from the
	// four-bytes-per-token count, so inline base64 no longer dominates it.
	DefaultTokenLoadImageTokens = 1024

	// DefaultTokenLoadAudioTokens is the default per-audio-part surcharge.
	DefaultTokenLoadAudioTokens = 1024

	// DefaultTokenLoadVideoTokens is the default per-video-part surcharge.
	DefaultTokenLoadVideoTokens = 2048

	// DefaultTokenLoadFileTokens is the default per-file surcharge for
	// Responses API input_file parts.
	DefaultTokenLoadFileTokens = 2048
)

type promptTokenEstimateConfig struct {
	imageTokens int
	audioTokens int
	videoTokens int
	fileTokens  int
}

var defaultPromptTokenEstimateConfig = loadPromptTokenEstimateConfig()

func loadPromptTokenEstimateConfig() promptTokenEstimateConfig {
	return promptTokenEstimateConfig{
		imageTokens: utils.LoadEnvNonNegativeInt("AIBRIX_TOKEN_LOAD_IMAGE_TOKENS", DefaultTokenLoadImageTokens),
		audioTokens: utils.LoadEnvNonNegativeInt("AIBRIX_TOKEN_LOAD_AUDIO_TOKENS", DefaultTokenLoadAudioTokens),
		videoTokens: utils.LoadEnvNonNegativeInt("AIBRIX_TOKEN_LOAD_VIDEO_TOKENS", DefaultTokenLoadVideoTokens),
		fileTokens:  utils.LoadEnvNonNegativeInt("AIBRIX_TOKEN_LOAD_FILE_TOKENS", DefaultTokenLoadFileTokens),
	}
}

// EstimatePromptTokens estimates the prompt length of a request from its body
// size when no token count is available. Text-only requests keep the original
// one-token-per-four-bytes heuristic. Chat media parts and Responses input_image
// and input_file parts have their URL or inline payload removed from the byte
// count and a configurable per-part token estimate added instead. Other media
// shapes, such as vLLM's image_embeds / image_pil, keep the body-byte fallback.
func EstimatePromptTokens(reqBody []byte) int {
	return estimatePromptTokensWithConfig(reqBody, defaultPromptTokenEstimateConfig)
}

// gjsonFieldNoCopy avoids copying reqBody into a string for gjson. The returned
// Result may reference the body's memory, so it must not outlive the body or be
// used while the body is mutated. The estimate consumes it synchronously, and
// the gateway does not mutate ReqBody during routing.
func gjsonFieldNoCopy(body []byte, path string) gjson.Result {
	return gjson.Get(unsafe.String(unsafe.SliceData(body), len(body)), path)
}

func estimatePromptTokensWithConfig(reqBody []byte, cfg promptTokenEstimateConfig) int {
	if len(reqBody) == 0 {
		return 0
	}
	shape := detectMediaShape(reqBody)
	if shape == shapeNone {
		return len(reqBody) / bytesPerTokenEstimate
	}

	// A request carries one top-level input shape, so walk the chat shape first
	// and only fall back to the Responses shape when it has no media part at all.
	// That keeps a body with media in both from being counted twice, while a
	// Responses request that also carries a decoy messages key still has its
	// input charged.
	var usage mediaUsage
	if shape == shapeChat {
		if messages := gjsonFieldNoCopy(reqBody, "messages"); messages.IsArray() {
			// Chat is the hot media path: the lenient gjson walk already reports
			// the exact payload bytes, and a truncated body is rejected by the
			// engine, so validating the whole body here would only add a second
			// full scan.
			usage.scanChatMessages(messages, cfg)
		}
	}
	if !usage.sawMedia {
		input := gjsonFieldNoCopy(reqBody, "input")
		if !input.IsArray() {
			return len(reqBody) / bytesPerTokenEstimate
		}
		// Responses bodies are validated before the walk: a truncated body can
		// still parse far enough to look like it has media, and subtracting a
		// payload that is not really there would mischarge the request.
		if !gjson.ValidBytes(reqBody) {
			return len(reqBody) / bytesPerTokenEstimate
		}
		usage.scanResponsesInput(input, cfg)
	}

	if usage.bytes == 0 && usage.tokens == 0 {
		return len(reqBody) / bytesPerTokenEstimate
	}
	textBytes := max(len(reqBody)-usage.bytes, 0)
	return textBytes/bytesPerTokenEstimate + usage.tokens
}

type mediaShape int

const (
	// shapeNone means the body has no top-level media part to subtract.
	shapeNone mediaShape = iota
	// shapeChat is a Chat Completions body with a media part in messages[].
	shapeChat
	// shapeResponses is a Responses body with an input_image or input_file part.
	shapeResponses
)

// detectMediaShape classifies the body from a few byte scans, keeping the common
// text-only path and tool schemas out of the JSON parser. Chat media only matters
// inside a messages array, and a Responses media part always carries its
// input_image / input_file type, so an "image_url" property or an "input"
// parameter in a tool schema does not look like media. Chats win when a body
// somehow has both shapes, so its parts are charged once.
func detectMediaShape(body []byte) mediaShape {
	if bytes.Contains(body, []byte(`"messages"`)) {
		if bytes.Contains(body, []byte(`"image_url"`)) ||
			bytes.Contains(body, []byte(`"audio_url"`)) ||
			bytes.Contains(body, []byte(`"input_audio"`)) ||
			bytes.Contains(body, []byte(`"video_url"`)) ||
			// Chat clients that pass a file part use the Responses input_file
			// shape; the chat walk already charged it before the shape split.
			bytes.Contains(body, []byte(`"input_file"`)) {
			return shapeChat
		}
	}
	if bytes.Contains(body, []byte(`"input_image"`)) || bytes.Contains(body, []byte(`"input_file"`)) {
		return shapeResponses
	}
	return shapeNone
}

// mediaUsage accumulates the request-body bytes that belong to media payloads
// and the token estimate charged for them.
type mediaUsage struct {
	bytes  int
	tokens int
	// sawMedia records that the walk visited a typed media part, even when its
	// surcharge is zero or its payload is empty. The chat shape owns such a
	// request, so a dual-shape body must not also be charged from input.
	sawMedia bool
}

func (u *mediaUsage) addPart(part gjson.Result, cfg promptTokenEstimateConfig) {
	typ := part.Get("type").String()
	switch typ {
	case "image_url", "input_image", "audio_url", "input_audio", "video_url", "input_file":
		u.sawMedia = true
	}
	if typ == "input_file" {
		// A typed file part costs tokens even when it references an uploaded
		// file by id and has no inline payload. Subtract every payload field
		// present, but apply the file surcharge only once.
		for _, key := range []string{"file_data", "file_url"} {
			field := part.Get(key)
			if field.Exists() && field.Type == gjson.String && len(field.Raw) > 2 {
				u.bytes += len(field.Raw)
			}
		}
		u.tokens += max(cfg.fileTokens, 0)
		return
	}
	field, tokens := mediaPayload(part, cfg)
	if !field.Exists() || field.Type != gjson.String || len(field.Raw) <= 2 {
		return
	}
	// Raw includes the JSON quotes and any escaping, so it is exactly
	// the number of request-body bytes this payload occupies.
	u.bytes += len(field.Raw)
	u.tokens += tokens
}

func (u *mediaUsage) scanContent(content gjson.Result, cfg promptTokenEstimateConfig) {
	if !content.IsArray() {
		return
	}
	content.ForEach(func(_, part gjson.Result) bool {
		u.addPart(part, cfg)
		return true
	})
}

func (u *mediaUsage) scanChatMessages(messages gjson.Result, cfg promptTokenEstimateConfig) {
	messages.ForEach(func(_, message gjson.Result) bool {
		u.scanContent(message.Get("content"), cfg)
		return true
	})
}

// scanResponsesInput walks a Responses input array, which can hold content parts
// directly or message items with their own content arrays.
func (u *mediaUsage) scanResponsesInput(input gjson.Result, cfg promptTokenEstimateConfig) {
	input.ForEach(func(_, item gjson.Result) bool {
		typ := item.Get("type").String()
		if typ == "input_image" || typ == "input_file" {
			u.addPart(item, cfg)
			return true
		}
		u.scanContent(item.Get("content"), cfg)
		return true
	})
}

func mediaPayload(part gjson.Result, cfg promptTokenEstimateConfig) (gjson.Result, int) {
	switch part.Get("type").String() {
	case "image_url":
		return getMediaField(part, "image_url"), max(cfg.imageTokens, 0)
	case "input_image":
		return getMediaField(part, "image_url"), max(cfg.imageTokens, 0)
	case "audio_url":
		return getMediaField(part, "audio_url"), max(cfg.audioTokens, 0)
	case "input_audio":
		field := part.Get("input_audio.data")
		if !field.Exists() || field.Type != gjson.String || len(field.Raw) <= 2 {
			field = part.Get("input_audio.url")
		}
		return field, max(cfg.audioTokens, 0)
	case "video_url":
		return getMediaField(part, "video_url"), max(cfg.videoTokens, 0)
	default:
		return gjson.Result{}, 0
	}
}

func getMediaField(part gjson.Result, key string) gjson.Result {
	field := part.Get(key + ".url")
	if !field.Exists() || field.Type != gjson.String || len(field.Raw) <= 2 {
		field = part.Get(key)
	}
	return field
}
