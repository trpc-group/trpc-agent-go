//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package responses

import (
	"encoding/base64"
	"errors"
	"io"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/model"
)

// The v3 SDK predates audio in Responses. Both user messages and function
// outputs use this same content part, unlike Chat Completions audio.
type inputAudio struct {
	Type     string `json:"type"`
	AudioURL string `json:"audio_url"`
}

const maxAudioURLBytes = 50 << 20

func audioPart(a *model.Audio) (inputAudio, error) {
	if a == nil {
		return inputAudio{}, errors.New("openai/responses: audio content part is empty")
	}
	// Preserve the URL precedence of model.Audio. Never fetch a remote URL.
	if a.URL != "" {
		prefix, data, ok := strings.Cut(a.URL, ";base64,")
		if !ok || !strings.HasPrefix(prefix, "data:audio/") || data == "" ||
			audioMIME(strings.TrimPrefix(prefix, "data:")) == "" || len(a.URL) > maxAudioURLBytes {
			return inputAudio{}, errors.New("openai/responses: expected a WAV or MP3 base64 audio data URL up to 50 MiB")
		}
		if n, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(data))); err != nil || n == 0 {
			return inputAudio{}, errors.New("openai/responses: invalid base64 audio data")
		}
		return inputAudio{Type: "input_audio", AudioURL: a.URL}, nil
	}
	mime := audioMIME(a.Format)
	if mime == "" || len(a.Data) == 0 {
		return inputAudio{}, errors.New("openai/responses: audio requires WAV or MP3 data and format")
	}
	url, err := audioDataURL(mime, a.Data)
	if err != nil {
		return inputAudio{}, err
	}
	return inputAudio{Type: "input_audio", AudioURL: url}, nil
}

func audioMIME(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "wav", "audio/wav", "audio/x-wav", "audio/wave":
		return "audio/wav"
	case "mp3", "mpeg", "audio/mp3", "audio/mpeg":
		return "audio/mpeg"
	}
	return ""
}

func audioDataURL(mime string, data []byte) (string, error) {
	prefix := "data:" + mime + ";base64,"
	if base64.StdEncoding.EncodedLen(len(data))+len(prefix) > maxAudioURLBytes {
		return "", errors.New("openai/responses: audio data URL exceeds 50 MiB")
	}
	return prefix + base64.StdEncoding.EncodeToString(data), nil
}
