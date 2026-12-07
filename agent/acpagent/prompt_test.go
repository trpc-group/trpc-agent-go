//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2026 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package acpagent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"testing"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"
	"github.com/stretchr/testify/require"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func TestPromptContentFromMessageSupportsTextAndResourceLinks(t *testing.T) {
	t.Parallel()

	text := "second part"
	message := model.Message{
		Content: "first part",
		ContentParts: []model.ContentPart{
			{
				Type: model.ContentTypeText,
				Text: &text,
			},
			{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     "notes.txt",
					URL:      "file:///tmp/notes.txt",
					Data:     []byte("inline data must not replace the link"),
					MimeType: "text/plain",
				},
			},
		},
	}
	blocks, err := promptContentFromMessage(
		context.Background(),
		message,
		acpsdk.PromptCapabilities{EmbeddedContext: true},
		defaultPromptInlineResourceMaxBytes,
	)
	require.NoError(t, err)
	require.Len(t, blocks, 3)
	require.Equal(t, "first part", blocks[0].Text.Text)
	require.Equal(t, "second part", blocks[1].Text.Text)
	require.Equal(t, "notes.txt", blocks[2].ResourceLink.Name)
	require.Equal(t, "file:///tmp/notes.txt", blocks[2].ResourceLink.Uri)
	require.Equal(t, "text/plain", *blocks[2].ResourceLink.MimeType)
}

func TestPromptContentFromMessageSupportsEmbeddedContext(t *testing.T) {
	t.Parallel()

	t.Run("text resource", func(t *testing.T) {
		t.Parallel()

		message := model.Message{
			ContentParts: []model.ContentPart{{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     "notes/readme.txt",
					URL:      "  ",
					Data:     []byte("# notes"),
					MimeType: "text/plain",
				},
			}},
		}
		blocks, err := promptContentFromMessage(
			context.Background(),
			message,
			acpsdk.PromptCapabilities{EmbeddedContext: true},
			defaultPromptInlineResourceMaxBytes,
		)
		require.NoError(t, err)
		require.Len(t, blocks, 1)
		require.NotNil(t, blocks[0].Resource)
		resource := blocks[0].Resource.Resource.TextResourceContents
		require.NotNil(t, resource)
		require.Equal(t, "file:///notes/readme.txt", resource.Uri)
		require.Equal(t, "# notes", resource.Text)
		require.NotNil(t, resource.MimeType)
		require.Equal(t, "text/plain", *resource.MimeType)
	})

	t.Run("binary resource", func(t *testing.T) {
		t.Parallel()

		data := []byte{0x25, 0x50, 0x44, 0x46}
		message := model.Message{
			ContentParts: []model.ContentPart{{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     "report.pdf",
					Data:     data,
					MimeType: "application/pdf",
				},
			}},
		}
		blocks, err := promptContentFromMessage(
			context.Background(),
			message,
			acpsdk.PromptCapabilities{EmbeddedContext: true},
			defaultPromptInlineResourceMaxBytes,
		)
		require.NoError(t, err)
		require.Len(t, blocks, 1)
		require.NotNil(t, blocks[0].Resource)
		resource := blocks[0].Resource.Resource.BlobResourceContents
		require.NotNil(t, resource)
		require.Equal(t, "file:///report.pdf", resource.Uri)
		require.Equal(t, base64.StdEncoding.EncodeToString(data), resource.Blob)
		require.NotNil(t, resource.MimeType)
		require.Equal(t, "application/pdf", *resource.MimeType)
	})
}

func TestPromptContentFromMessageWarnsAndDropsUnavailableInlineFiles(t *testing.T) {
	logs := captureACPWarnLogs(t)

	tests := []struct {
		name         string
		capabilities acpsdk.PromptCapabilities
		maxBytes     int64
		data         []byte
		wantLog      string
	}{
		{
			name:    "capability disabled",
			data:    []byte("inline"),
			wantLog: "inline file resource is not supported by agent",
		},
		{
			name:         "inline resources disabled",
			capabilities: acpsdk.PromptCapabilities{EmbeddedContext: true},
			data:         []byte("inline"),
			wantLog:      "inline file resource exceeds limit",
		},
		{
			name:         "over limit",
			capabilities: acpsdk.PromptCapabilities{EmbeddedContext: true},
			maxBytes:     3,
			data:         []byte("inline"),
			wantLog:      "inline file resource exceeds limit",
		},
	}
	for _, test := range tests {
		message := model.Message{
			Content: "inspect",
			ContentParts: []model.ContentPart{{
				Type: model.ContentTypeFile,
				File: &model.File{
					Name:     "notes.txt",
					Data:     test.data,
					MimeType: "text/plain",
				},
			}},
		}
		blocks, err := promptContentFromMessage(
			context.Background(),
			message,
			test.capabilities,
			test.maxBytes,
		)
		require.NoError(t, err, test.name)
		require.Len(t, blocks, 1, test.name)
		require.Equal(t, "inspect", blocks[0].Text.Text, test.name)
		require.Contains(t, logs.String(), test.wantLog, test.name)
		logs.reset()
	}
}

func TestPromptContentFromMessageSupportsAdvertisedMedia(t *testing.T) {
	t.Parallel()

	imageData := []byte("image-bytes")
	audioData := []byte("audio-bytes")
	message := model.Message{
		Content: "inspect",
		ContentParts: []model.ContentPart{
			{
				Type:  model.ContentTypeImage,
				Image: &model.Image{Data: imageData, Format: "png"},
			},
			{
				Type:  model.ContentTypeAudio,
				Audio: &model.Audio{Data: audioData, Format: "wav"},
			},
		},
	}
	blocks, err := promptContentFromMessage(
		context.Background(),
		message,
		acpsdk.PromptCapabilities{Image: true, Audio: true},
		defaultPromptInlineResourceMaxBytes,
	)
	require.NoError(t, err)
	require.Len(t, blocks, 3)
	require.Equal(t, "inspect", blocks[0].Text.Text)
	require.NotNil(t, blocks[1].Image)
	require.Equal(t, base64.StdEncoding.EncodeToString(imageData), blocks[1].Image.Data)
	require.Equal(t, "image/png", blocks[1].Image.MimeType)
	require.NotNil(t, blocks[2].Audio)
	require.Equal(t, base64.StdEncoding.EncodeToString(audioData), blocks[2].Audio.Data)
	require.Equal(t, "audio/wav", blocks[2].Audio.MimeType)
}

func TestPromptContentFromMessageConvertsURLMedia(t *testing.T) {
	t.Parallel()

	t.Run("data URL", func(t *testing.T) {
		t.Parallel()

		message := model.Message{
			ContentParts: []model.ContentPart{
				{
					Type: model.ContentTypeImage,
					Image: &model.Image{
						URL: "data:image/png;base64," +
							base64.StdEncoding.EncodeToString([]byte("image-bytes")),
					},
				},
				{
					Type: model.ContentTypeAudio,
					Audio: &model.Audio{
						URL: "data:audio/wav;base64," +
							base64.StdEncoding.EncodeToString([]byte("audio-bytes")),
					},
				},
			},
		}
		blocks, err := promptContentFromMessage(
			context.Background(),
			message,
			acpsdk.PromptCapabilities{Image: true, Audio: true},
			defaultPromptInlineResourceMaxBytes,
		)
		require.NoError(t, err)
		require.Len(t, blocks, 2)
		require.Equal(t,
			base64.StdEncoding.EncodeToString([]byte("image-bytes")),
			blocks[0].Image.Data)
		require.Equal(t, "image/png", blocks[0].Image.MimeType)
		require.Equal(t,
			base64.StdEncoding.EncodeToString([]byte("audio-bytes")),
			blocks[1].Audio.Data)
		require.Equal(t, "audio/wav", blocks[1].Audio.MimeType)
	})

	t.Run("remote URL", func(t *testing.T) {
		t.Parallel()

		message := model.Message{
			ContentParts: []model.ContentPart{
				{
					Type:  model.ContentTypeImage,
					Image: &model.Image{URL: "https://example.test/image.png"},
				},
				{
					Type:  model.ContentTypeAudio,
					Audio: &model.Audio{URL: "https://example.test/audio.mp3"},
				},
			},
		}
		blocks, err := promptContentFromMessage(
			context.Background(),
			message,
			acpsdk.PromptCapabilities{Image: true, Audio: true},
			defaultPromptInlineResourceMaxBytes,
		)
		require.NoError(t, err)
		require.Len(t, blocks, 2)
		require.Equal(t, "image.png", blocks[0].ResourceLink.Name)
		require.Equal(t, "https://example.test/image.png", blocks[0].ResourceLink.Uri)
		require.Equal(t, "audio.mp3", blocks[1].ResourceLink.Name)
		require.Equal(t, "https://example.test/audio.mp3", blocks[1].ResourceLink.Uri)
	})
}

func TestPromptContentFromMessageWarnsAndDropsUnadvertisedMedia(t *testing.T) {
	logs := captureACPWarnLogs(t)

	message := model.Message{
		Content: "inspect",
		ContentParts: []model.ContentPart{
			{
				Type:  model.ContentTypeImage,
				Image: &model.Image{URL: "https://example.test/image.png"},
			},
			{
				Type:  model.ContentTypeAudio,
				Audio: &model.Audio{URL: "https://example.test/audio.mp3"},
			},
		},
	}
	blocks, err := promptContentFromMessage(
		context.Background(),
		message,
		acpsdk.PromptCapabilities{},
		defaultPromptInlineResourceMaxBytes,
	)
	require.NoError(t, err)
	require.Len(t, blocks, 1)
	require.Equal(t, "inspect", blocks[0].Text.Text)
	require.Contains(t, logs.String(), "prompt media is not supported by agent")
	require.Contains(t, logs.String(), "media_type=image")
	require.Contains(t, logs.String(), "media_type=audio")
}

func TestPromptContentFromMessageRejectsUnsupportedContent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		message      model.Message
		capabilities acpsdk.PromptCapabilities
		want         string
	}{
		{name: "empty", want: "prompt is empty"},
		{
			name: "video",
			message: model.Message{
				ContentParts: []model.ContentPart{{
					Type:  model.ContentTypeVideo,
					Video: &model.Video{URL: "https://example.test/video.mp4"},
				}},
			},
			want: "is not supported",
		},
		{
			name: "nil image",
			message: model.Message{
				ContentParts: []model.ContentPart{{
					Type: model.ContentTypeImage,
				}},
			},
			capabilities: acpsdk.PromptCapabilities{Image: true},
			want:         "has no image",
		},
		{
			name: "empty image",
			message: model.Message{
				ContentParts: []model.ContentPart{{
					Type:  model.ContentTypeImage,
					Image: &model.Image{},
				}},
			},
			capabilities: acpsdk.PromptCapabilities{Image: true},
			want:         "image content is empty",
		},
		{
			name: "file without URL",
			message: model.Message{
				ContentParts: []model.ContentPart{{
					Type: model.ContentTypeFile,
					File: &model.File{Name: "notes.txt"},
				}},
			},
			want: "has no URL or data",
		},
		{
			name: "nil file",
			message: model.Message{
				ContentParts: []model.ContentPart{{
					Type: model.ContentTypeFile,
				}},
			},
			want: "has no file",
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := promptContentFromMessage(
				context.Background(),
				test.message,
				test.capabilities,
				defaultPromptInlineResourceMaxBytes,
			)
			require.ErrorContains(t, err, test.want)
		})
	}
}

func TestSessionUpdateTranslatorMapsStreamingEvents(t *testing.T) {
	t.Parallel()

	translator := newSessionUpdateTranslator("invocation-1", "agent")

	messageEvents, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.UpdateAgentMessageText("hello"),
	})
	require.NoError(t, err)
	require.Len(t, messageEvents, 1)
	require.True(t, messageEvents[0].Response.IsPartial)
	require.Equal(t, "hello", messageEvents[0].Response.Choices[0].Delta.Content)

	link := acpsdk.ResourceLinkBlock("notes.txt", "file:///tmp/notes.txt")
	mimeType := "text/plain"
	link.ResourceLink.MimeType = &mimeType
	linkEvents, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.UpdateAgentMessage(link),
	})
	require.NoError(t, err)
	require.Len(t, linkEvents, 1)
	linkParts := linkEvents[0].Response.Choices[0].Delta.ContentParts
	require.Len(t, linkParts, 1)
	require.Equal(t, model.ContentTypeFile, linkParts[0].Type)
	require.Equal(t, "file:///tmp/notes.txt", linkParts[0].File.URL)
	require.Equal(t, "text/plain", linkParts[0].File.MimeType)

	thoughtEvents, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.UpdateAgentThoughtText("thinking"),
	})
	require.NoError(t, err)
	require.Len(t, thoughtEvents, 1)
	require.Equal(t, "thinking", thoughtEvents[0].Response.Choices[0].Delta.ReasoningContent)

	toolEvents, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.StartToolCall(
			"tool-1",
			"Read file",
			acpsdk.WithStartRawInput(map[string]any{"path": "file.txt"}),
		),
	})
	require.NoError(t, err)
	require.Len(t, toolEvents, 1)
	toolCalls := toolEvents[0].Response.Choices[0].Message.ToolCalls
	require.Len(t, toolCalls, 1)
	require.Equal(t, "tool-1", toolCalls[0].ID)
	require.Equal(t, "Read file", toolCalls[0].Function.Name)
	require.JSONEq(t, `{"path":"file.txt"}`, string(toolCalls[0].Function.Arguments))
	require.Contains(t, toolEvents[0].Extensions, acpToolUpdateExtension)

	planEvents, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.UpdatePlan(acpsdk.PlanEntry{
			Content:  "Inspect file",
			Priority: acpsdk.PlanEntryPriorityHigh,
			Status:   acpsdk.PlanEntryStatusInProgress,
		}),
	})
	require.NoError(t, err)
	require.Len(t, planEvents, 1)
	require.Contains(t, planEvents[0].Extensions, acpPlanExtension)

	ignored, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.SessionUpdate{},
	})
	require.NoError(t, err)
	require.Empty(t, ignored)
}

func TestSessionUpdateTranslatorIsolatesResourceLinks(t *testing.T) {
	t.Parallel()

	translator := newSessionUpdateTranslator("invocation-1", "agent")
	link := acpsdk.ResourceLinkBlock("notes.txt", "file:///original.txt")
	events, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.UpdateAgentMessage(link),
	})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.NotNil(t, events[0].Choices[0].Delta.ContentParts[0].File)

	events[0].Choices[0].Delta.ContentParts[0].File.URL = "file:///mutated.txt"
	final := translator.finalEvent(acpsdk.PromptResponse{})
	require.Len(t, final.Choices[0].Message.ContentParts, 1)
	require.Equal(t, "file:///original.txt",
		final.Choices[0].Message.ContentParts[0].File.URL)
}

func TestSessionUpdateTranslatorMapsAgentMediaAndEmbeddedResources(t *testing.T) {
	t.Parallel()

	t.Run("image", func(t *testing.T) {
		t.Parallel()

		translator := newSessionUpdateTranslator("invocation-1", "agent")
		encoded := base64.StdEncoding.EncodeToString([]byte("image-bytes"))
		block := acpsdk.ImageBlock(encoded, "image/png")
		uri := "https://example.test/image.png"
		block.Image.Uri = &uri
		events, err := translator.translate(acpsdk.SessionNotification{
			Update: acpsdk.UpdateAgentMessage(block),
		})
		require.NoError(t, err)
		require.Len(t, events, 1)
		part := events[0].Choices[0].Delta.ContentParts[0]
		require.Equal(t, model.ContentTypeImage, part.Type)
		require.Equal(t, []byte("image-bytes"), part.Image.Data)
		require.Equal(t, "image/png", part.Image.Format)
		require.Equal(t, uri, part.Image.URL)

		part.Image.Data[0] = 'x'
		final := translator.finalEvent(acpsdk.PromptResponse{})
		require.Equal(t, []byte("image-bytes"),
			final.Choices[0].Message.ContentParts[0].Image.Data)
	})

	t.Run("audio", func(t *testing.T) {
		t.Parallel()

		translator := newSessionUpdateTranslator("invocation-1", "agent")
		encoded := base64.StdEncoding.EncodeToString([]byte("audio-bytes"))
		events, err := translator.translate(acpsdk.SessionNotification{
			Update: acpsdk.UpdateAgentMessage(
				acpsdk.AudioBlock(encoded, "audio/wav"),
			),
		})
		require.NoError(t, err)
		require.Len(t, events, 1)
		part := events[0].Choices[0].Delta.ContentParts[0]
		require.Equal(t, model.ContentTypeAudio, part.Type)
		require.Equal(t, []byte("audio-bytes"), part.Audio.Data)
		require.Equal(t, "audio/wav", part.Audio.Format)
	})

	t.Run("text resource", func(t *testing.T) {
		t.Parallel()

		translator := newSessionUpdateTranslator("invocation-1", "agent")
		mimeType := "text/plain"
		events, err := translator.translate(acpsdk.SessionNotification{
			Update: acpsdk.UpdateAgentMessage(acpsdk.ResourceBlock(
				acpsdk.EmbeddedResourceResource{
					TextResourceContents: &acpsdk.TextResourceContents{
						Uri:      "file:///tmp/notes.txt",
						MimeType: &mimeType,
						Text:     "notes",
					},
				},
			)),
		})
		require.NoError(t, err)
		require.Len(t, events, 1)
		part := events[0].Choices[0].Delta.ContentParts[0]
		require.Equal(t, model.ContentTypeFile, part.Type)
		require.Equal(t, "notes.txt", part.File.Name)
		require.Equal(t, []byte("notes"), part.File.Data)
		require.Equal(t, mimeType, part.File.MimeType)
	})

	t.Run("binary resource", func(t *testing.T) {
		t.Parallel()

		translator := newSessionUpdateTranslator("invocation-1", "agent")
		mimeType := "application/octet-stream"
		events, err := translator.translate(acpsdk.SessionNotification{
			Update: acpsdk.UpdateAgentMessage(acpsdk.ResourceBlock(
				acpsdk.EmbeddedResourceResource{
					BlobResourceContents: &acpsdk.BlobResourceContents{
						Uri:      "file:///tmp/data.bin",
						MimeType: &mimeType,
						Blob: base64.StdEncoding.EncodeToString(
							[]byte{0x01, 0x02},
						),
					},
				},
			)),
		})
		require.NoError(t, err)
		require.Len(t, events, 1)
		part := events[0].Choices[0].Delta.ContentParts[0]
		require.Equal(t, model.ContentTypeFile, part.Type)
		require.Equal(t, "data.bin", part.File.Name)
		require.Equal(t, []byte{0x01, 0x02}, part.File.Data)
		require.Equal(t, mimeType, part.File.MimeType)
	})

	t.Run("invalid base64", func(t *testing.T) {
		t.Parallel()

		translator := newSessionUpdateTranslator("invocation-1", "agent")
		_, err := translator.translate(acpsdk.SessionNotification{
			Update: acpsdk.UpdateAgentMessage(
				acpsdk.ImageBlock("not-base64", "image/png"),
			),
		})
		require.ErrorContains(t, err, "decode image content")
	})
}

func TestSessionUpdateTranslatorPreservesToolNameOnTitleUpdate(t *testing.T) {
	t.Parallel()

	translator := newSessionUpdateTranslator("invocation-1", "agent")
	name := "read_file"
	events, err := translator.toolCallEvent(&acpsdk.SessionUpdateToolCall{
		ToolCallId: "tool-1",
		Name:       &name,
		Title:      "Read notes",
		RawInput:   map[string]any{"path": "notes.txt"},
	})
	require.NoError(t, err)
	require.Len(t, events, 1)

	status := acpsdk.ToolCallStatusCompleted
	title := "Read notes again"
	completed, err := translator.toolCallUpdateEvent(&acpsdk.SessionToolCallUpdate{
		ToolCallId: "tool-1",
		Status:     &status,
		Title:      &title,
		RawOutput:  "contents",
	})
	require.NoError(t, err)
	require.Len(t, completed, 2)
	require.Equal(t, "read_file",
		completed[0].Choices[0].Message.ToolCalls[0].Function.Name)
	require.Equal(t, "read_file", completed[1].Choices[0].Message.ToolName)
}

func TestSessionUpdateTranslatorCopiesToolArgumentsPerEvent(t *testing.T) {
	t.Parallel()

	translator := newSessionUpdateTranslator("invocation-1", "agent")
	events, err := translator.toolCallEvent(&acpsdk.SessionUpdateToolCall{
		ToolCallId: "tool-1",
		Title:      "Read file",
		RawInput:   map[string]any{"path": "file.txt"},
	})
	require.NoError(t, err)
	require.Len(t, events, 1)
	arguments := events[0].Choices[0].Message.ToolCalls[0].Function.Arguments
	require.NotEmpty(t, arguments)
	arguments[0] = 'x'

	status := acpsdk.ToolCallStatusCompleted
	completed, err := translator.toolCallUpdateEvent(&acpsdk.SessionToolCallUpdate{
		ToolCallId: "tool-1",
		Status:     &status,
		RawOutput:  "contents",
	})
	require.NoError(t, err)
	require.Len(t, completed, 2)
	require.JSONEq(t, `{"path":"file.txt"}`,
		string(completed[0].Choices[0].Message.ToolCalls[0].Function.Arguments))
}

func TestSessionUpdateTranslatorEmitsPersistableToolLifecycle(t *testing.T) {
	t.Parallel()

	translator := newSessionUpdateTranslator("invocation-1", "agent")
	startEvents, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.StartToolCall(
			"tool-1",
			"Read file",
			acpsdk.WithStartRawInput(map[string]any{"path": "file.txt"}),
		),
	})
	require.NoError(t, err)
	require.Len(t, startEvents, 1)
	require.True(t, startEvents[0].IsPartial)

	status := acpsdk.ToolCallStatusCompleted
	completedEvents, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.SessionUpdate{ToolCallUpdate: &acpsdk.SessionToolCallUpdate{
			ToolCallId: "tool-1",
			Status:     &status,
			RawOutput:  "file contents",
		}},
	})
	require.NoError(t, err)
	require.Len(t, completedEvents, 2)

	call := completedEvents[0]
	require.False(t, call.IsPartial)
	require.True(t, call.IsToolCallResponse())
	require.Len(t, call.Choices[0].Message.ToolCalls, 1)
	require.Equal(t, "tool-1", call.Choices[0].Message.ToolCalls[0].ID)
	require.Equal(t, "Read file", call.Choices[0].Message.ToolCalls[0].Function.Name)
	require.JSONEq(t, `{"path":"file.txt"}`, string(call.Choices[0].Message.ToolCalls[0].Function.Arguments))
	require.Contains(t, call.Extensions, acpToolUpdateExtension)

	result := completedEvents[1]
	require.False(t, result.IsPartial)
	require.True(t, result.IsToolResultResponse())
	require.Equal(t, model.ObjectTypeToolResponse, result.Object)
	require.Equal(t, "tool-1", result.Choices[0].Message.ToolID)
	require.Equal(t, "Read file", result.Choices[0].Message.ToolName)
	require.Equal(t, "file contents", result.Choices[0].Message.Content)
	require.Contains(t, result.Extensions, acpToolUpdateExtension)

	duplicateEvents, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.SessionUpdate{ToolCallUpdate: &acpsdk.SessionToolCallUpdate{
			ToolCallId: "tool-1",
			Status:     &status,
			RawOutput:  "file contents",
		}},
	})
	require.NoError(t, err)
	require.Empty(t, duplicateEvents)
}

func TestSessionUpdateTranslatorMapsFailedToolResultContent(t *testing.T) {
	t.Parallel()

	translator := newSessionUpdateTranslator("invocation-1", "agent")
	status := acpsdk.ToolCallStatusFailed
	events, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.SessionUpdate{ToolCallUpdate: &acpsdk.SessionToolCallUpdate{
			ToolCallId: "tool-2",
			Title:      acpsdk.Ptr("Write file"),
			Status:     &status,
			Content: []acpsdk.ToolCallContent{{
				Content: &acpsdk.ToolCallContentContent{
					Content: acpsdk.TextBlock("permission denied"),
				},
			}},
		}},
	})
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.False(t, events[0].IsPartial)
	require.True(t, events[0].IsToolCallResponse())
	require.True(t, events[1].IsToolResultResponse())
	require.Equal(t, "permission denied", events[1].Choices[0].Message.Content)
}

func TestSessionUpdateTranslatorBuildsSingleFinalResponse(t *testing.T) {
	t.Parallel()

	translator := newSessionUpdateTranslator("invocation-1", "agent")
	_, err := translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.UpdateAgentMessageText("hello"),
	})
	require.NoError(t, err)
	_, err = translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.UpdateAgentMessageText(" world"),
	})
	require.NoError(t, err)
	_, err = translator.translate(acpsdk.SessionNotification{
		Update: acpsdk.UpdateAgentThoughtText("thinking"),
	})
	require.NoError(t, err)

	final := translator.finalEvent(acpsdk.PromptResponse{
		StopReason: acpsdk.StopReasonEndTurn,
		Usage: &acpsdk.Usage{
			InputTokens:  3,
			OutputTokens: 5,
			TotalTokens:  8,
		},
	})
	require.NotNil(t, final)
	require.True(t, final.Response.Done)
	require.False(t, final.Response.IsPartial)
	require.Equal(t, model.ObjectTypeChatCompletion, final.Response.Object)
	require.NotEqual(t, model.ObjectTypeRunnerCompletion, final.Response.Object)
	require.NotNil(t, final.Choices[0].FinishReason)
	require.Equal(t, "stop", *final.Choices[0].FinishReason)
	require.Equal(t, "hello world", final.Response.Choices[0].Message.Content)
	require.Equal(t, "thinking", final.Response.Choices[0].Message.ReasoningContent)
	require.Equal(t, 3, final.Response.Usage.PromptTokens)
	require.Equal(t, 5, final.Response.Usage.CompletionTokens)
	require.Equal(t, 8, final.Response.Usage.TotalTokens)
}

func TestSessionUpdateTranslatorExposesOtherKnownUpdates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		kind   string
		update acpsdk.SessionUpdate
	}{
		{
			kind:   "user_message_chunk",
			update: acpsdk.UpdateUserMessageText("hello"),
		},
		{
			kind: "plan_update",
			update: acpsdk.SessionUpdate{PlanUpdate: &acpsdk.SessionPlanUpdate{
				Plan: acpsdk.PlanUpdateContent{
					Markdown: &acpsdk.PlanUpdateContentMarkdown{
						Type:    "markdown",
						PlanId:  "plan-1",
						Content: "# Plan",
					},
				},
			}},
		},
		{
			kind:   "plan_removed",
			update: acpsdk.SessionUpdate{PlanRemoved: &acpsdk.SessionUpdatePlanRemoved{}},
		},
		{
			kind: "available_commands_update",
			update: acpsdk.SessionUpdate{
				AvailableCommandsUpdate: &acpsdk.SessionAvailableCommandsUpdate{},
			},
		},
		{
			kind: "current_mode_update",
			update: acpsdk.SessionUpdate{
				CurrentModeUpdate: &acpsdk.SessionCurrentModeUpdate{},
			},
		},
		{
			kind: "session_info_update",
			update: acpsdk.SessionUpdate{
				SessionInfoUpdate: &acpsdk.SessionSessionInfoUpdate{},
			},
		},
		{
			kind: "usage_update",
			update: acpsdk.SessionUpdate{
				UsageUpdate: &acpsdk.SessionUsageUpdate{},
			},
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.kind, func(t *testing.T) {
			t.Parallel()
			translator := newSessionUpdateTranslator("invocation-1", "agent")
			events, err := translator.translate(acpsdk.SessionNotification{
				Update: test.update,
			})
			require.NoError(t, err)
			require.Len(t, events, 1)
			raw, ok := events[0].Extensions[acpSessionUpdateExtension]
			require.True(t, ok)
			var payload sessionUpdateExtensionPayload
			require.NoError(t, json.Unmarshal(raw, &payload))
			require.Equal(t, test.kind, payload.Kind)
			require.NotEmpty(t, payload.Update)
		})
	}
}

func TestSessionUpdateTranslatorMapsStopReason(t *testing.T) {
	t.Parallel()

	tests := []struct {
		reason acpsdk.StopReason
		want   string
	}{
		{reason: acpsdk.StopReasonEndTurn, want: "stop"},
		{reason: acpsdk.StopReasonMaxTokens, want: "length"},
		{reason: acpsdk.StopReasonMaxTurnRequests, want: "max_turn_requests"},
		{reason: acpsdk.StopReasonRefusal, want: "refusal"},
		{reason: acpsdk.StopReasonCancelled, want: "cancelled"},
		{reason: acpsdk.StopReason("future_reason"), want: "future_reason"},
	}
	for _, test := range tests {
		test := test
		t.Run(string(test.reason), func(t *testing.T) {
			t.Parallel()
			translator := newSessionUpdateTranslator("invocation-1", "agent")
			final := translator.finalEvent(acpsdk.PromptResponse{
				StopReason: test.reason,
			})
			require.NotNil(t, final.Choices[0].FinishReason)
			require.Equal(t, test.want, *final.Choices[0].FinishReason)
		})
	}

	final := newSessionUpdateTranslator("invocation-1", "agent").
		finalEvent(acpsdk.PromptResponse{})
	require.Nil(t, final.Choices[0].FinishReason)
}

func TestEmitEventKeepsStateDeltaPendingUntilDelivered(t *testing.T) {
	t.Parallel()

	acpAgent := &ACPAgent{config: processConfig{Name: "test-agent"}}
	binding := &acpSession{
		stateDelta: session.StateMap{
			"state-key": []byte("state-value"),
		},
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	first := event.New("invocation-1", "test-agent")
	err := acpAgent.emitEvent(
		canceledCtx,
		nil,
		binding,
		make(chan *event.Event),
		first,
	)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []byte("state-value"), first.StateDelta["state-key"])

	out := make(chan *event.Event, 1)
	second := event.New("invocation-1", "test-agent")
	require.NoError(t, acpAgent.emitEvent(
		context.Background(),
		nil,
		binding,
		out,
		second,
	))
	require.Equal(t, []byte("state-value"), second.StateDelta["state-key"])

	third := event.New("invocation-1", "test-agent")
	require.False(t, binding.applyStateDelta(third))
}

func TestCancelPromptAndWaitRetiresBlockedCancelWrite(t *testing.T) {
	t.Parallel()

	stdin := newBlockingWriteCloser()
	peerReader, peerWriter := io.Pipe()
	t.Cleanup(func() {
		_ = peerReader.Close()
		_ = peerWriter.Close()
	})
	processCtx, processCancel := context.WithCancel(context.Background())
	t.Cleanup(processCancel)
	process := &processConnection{
		generation: 1,
		stdin:      stdin,
		connection: acpsdk.NewClientSideConnection(
			&protocolClient{},
			stdin,
			peerReader,
		),
		ctx:         processCtx,
		cancel:      processCancel,
		done:        make(chan struct{}),
		activeTurns: newActiveTurnRegistry(),
	}
	manager := &connectionManager{current: process}
	store := newACPSessionStore()
	acpAgent := &ACPAgent{
		config:      processConfig{Name: "test-agent"},
		sessions:    store,
		connections: manager,
	}
	key := session.Key{AppName: "app", UserID: "user", SessionID: "blocked-cancel"}
	binding := acpAgent.newSessionBinding(
		key,
		"remote",
		process,
		time.Time{},
		nil,
		sessionConfiguration{},
	)
	store.put(binding)
	invocation := &agent.Invocation{
		InvocationID: "invocation-1",
		Session:      &session.Session{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result := make(chan error, 1)
	go func() {
		result <- acpAgent.cancelPromptAndWait(
			ctx,
			invocation,
			binding,
			make(chan promptResult),
		)
	}()
	select {
	case <-stdin.started:
	case <-time.After(time.Second):
		t.Fatal("session/cancel write did not start")
	}
	select {
	case err := <-result:
		require.ErrorIs(t, err, errPromptCancelUnconfirmed)
	case <-time.After(2 * time.Second):
		t.Fatal("blocked session/cancel write was not bounded")
	}

	manager.mu.Lock()
	require.Nil(t, manager.current)
	manager.mu.Unlock()
	select {
	case <-stdin.closed:
	default:
		t.Fatal("blocked stdin was not closed during process retirement")
	}
	require.True(t, binding.retired.Load())
}

func TestPromptBindingCurrentValidatesSessionAndProcess(t *testing.T) {
	t.Parallel()

	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "session",
	}
	process := &processConnection{generation: 2}
	manager := &connectionManager{current: process}
	store := newACPSessionStore()
	acpAgent := &ACPAgent{
		sessions:    store,
		connections: manager,
	}
	binding := &acpSession{
		key:        key,
		id:         "session-1",
		generation: 2,
		process:    process,
		promptGate: make(chan struct{}, 1),
	}
	store.put(binding)

	var nilAgent *ACPAgent
	require.False(t, nilAgent.promptBindingCurrent(binding))
	require.False(t, acpAgent.promptBindingCurrent(nil))
	require.True(t, acpAgent.promptBindingCurrent(binding))

	binding.retire()
	require.False(t, acpAgent.promptBindingCurrent(binding))
	binding.retired.Store(false)

	require.False(t, (&ACPAgent{
		connections: manager,
	}).promptBindingCurrent(binding))
	require.False(t, (&ACPAgent{
		sessions: store,
	}).promptBindingCurrent(binding))

	withoutProcess := &acpSession{
		key:        key,
		id:         "session-2",
		generation: 2,
		promptGate: make(chan struct{}, 1),
	}
	store.put(withoutProcess)
	require.False(t, acpAgent.promptBindingCurrent(withoutProcess))

	store.put(binding)
	manager.current = &processConnection{generation: 2}
	require.False(t, acpAgent.promptBindingCurrent(binding))
	manager.current = process
	binding.generation = 1
	require.False(t, acpAgent.promptBindingCurrent(binding))
}

func TestAcquirePromptSessionReportsRetiredBindingAndReplacementFailure(t *testing.T) {
	t.Parallel()

	acpAgent := &ACPAgent{
		config:      processConfig{Name: "test-agent"},
		sessions:    newACPSessionStore(),
		connections: &connectionManager{closed: true},
	}
	service := inmemory.NewSessionService()
	invocation := newSessionInvocation(t, service, session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "session",
	})
	stale := &acpSession{
		key:        session.Key{AppName: "app", UserID: "user", SessionID: "session"},
		promptGate: make(chan struct{}, 1),
	}
	stale.promptGate <- struct{}{}
	stale.retire()

	next, err := acpAgent.acquirePromptSession(
		context.Background(),
		invocation,
		stale,
	)
	require.Nil(t, next)
	require.ErrorIs(t, err, errSessionRetired)
	require.ErrorIs(t, err, errAgentClosed)
}

func TestCancelPromptAndWaitReturnsCompletedResult(t *testing.T) {
	t.Parallel()

	results := make(chan promptResult, 1)
	results <- promptResult{}
	require.NoError(t, (&ACPAgent{}).cancelPromptAndWait(
		context.Background(),
		nil,
		nil,
		results,
	))
}

func TestDrainPromptResultUpdatesReportsOverflow(t *testing.T) {
	t.Parallel()

	turn := newActiveTurn(
		context.Background(),
		&agent.Invocation{InvocationID: "invocation-1"},
		func() {},
	)
	for i := 0; i < defaultSessionUpdateQueueSize; i++ {
		require.NoError(t, turn.enqueue(acpsdk.SessionNotification{
			Update: acpsdk.UpdateAgentMessageText("queued"),
		}))
	}
	require.ErrorIs(t, turn.enqueue(acpsdk.SessionNotification{
		Update: acpsdk.UpdateAgentMessageText("overflow"),
	}), errSessionUpdateOverflow)

	out := make(chan *event.Event, defaultPromptDeliveryQueueSize+1)
	acpAgent := &ACPAgent{config: processConfig{Name: "test-agent"}}
	invocation := &agent.Invocation{InvocationID: "invocation-1"}
	delivery := newPromptDelivery(
		acpAgent,
		context.Background(),
		invocation,
		&acpSession{},
		out,
		nil,
	)
	stopped := acpAgent.drainPromptResultUpdates(
		turn,
		newSessionUpdateTranslator("invocation-1", "test-agent"),
		delivery,
	)
	require.True(t, stopped)
	delivery.close()

	for evt := range out {
		if evt.Error == nil {
			continue
		}
		require.NotNil(t, evt.Error)
		require.Equal(t, errSessionUpdateOverflow.Error(), evt.Error.Message)
		return
	}
	t.Fatal("overflow terminal event was not emitted")
}

func TestEmitTerminalErrorPreservesStateDeltaOnlyForLiveBinding(t *testing.T) {
	t.Parallel()

	acpAgent := &ACPAgent{config: processConfig{Name: "test-agent"}}
	invocation := &agent.Invocation{InvocationID: "invocation-1"}
	newBinding := func() *acpSession {
		return &acpSession{
			stateDelta: session.StateMap{
				"session-id": []byte("remote-session"),
			},
		}
	}

	liveOut := make(chan *event.Event, 1)
	acpAgent.emitTerminalError(
		context.Background(),
		invocation,
		newBinding(),
		liveOut,
		errSessionUpdateOverflow,
	)
	liveEvent := <-liveOut
	require.Equal(t, []byte("remote-session"), liveEvent.StateDelta["session-id"])

	retiredBinding := newBinding()
	retiredBinding.retire()
	retiredOut := make(chan *event.Event, 1)
	acpAgent.emitTerminalError(
		context.Background(),
		invocation,
		retiredBinding,
		retiredOut,
		errSessionUpdateOverflow,
	)
	retiredEvent := <-retiredOut
	require.Empty(t, retiredEvent.StateDelta)
}

func TestClearPromptSessionStateIgnoresUnavailableOrReplacedSession(t *testing.T) {
	t.Parallel()

	key := session.Key{
		AppName:   "app",
		UserID:    "user",
		SessionID: "session",
	}
	store := newACPSessionStore()
	acpAgent := &ACPAgent{sessions: store}
	stale := &acpSession{key: key, id: "session-1"}

	require.NoError(t, acpAgent.clearPromptSessionState(
		context.Background(),
		nil,
		stale,
	))
	require.NoError(t, acpAgent.clearPromptSessionState(
		context.Background(),
		&agent.Invocation{},
		stale,
	))
	require.NoError(t, acpAgent.clearPromptSessionState(
		context.Background(),
		&agent.Invocation{Session: &session.Session{}},
		stale,
	))

	replacement := &acpSession{key: key, id: "session-2"}
	store.put(replacement)
	require.NoError(t, acpAgent.clearPromptSessionState(
		context.Background(),
		&agent.Invocation{
			Session:        &session.Session{},
			SessionService: inmemory.NewSessionService(),
		},
		stale,
	))
}

func TestPromptDeliveryStopsAfterContextCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan *event.Event, 1)
	delivery := newPromptDelivery(
		&ACPAgent{config: processConfig{Name: "test-agent"}},
		ctx,
		&agent.Invocation{InvocationID: "invocation-1"},
		&acpSession{},
		out,
		nil,
	)
	cancel()
	delivery.close()
	select {
	case _, ok := <-out:
		require.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("prompt delivery did not close after context cancellation")
	}
}

func TestToolRawOutputTextConversion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     any
		want    string
		wantErr bool
	}{
		{name: "nil"},
		{name: "string", raw: "raw output", want: "raw output"},
		{name: "bytes", raw: []byte("byte output"), want: "byte output"},
		{
			name: "json string",
			raw:  json.RawMessage(`"json string"`),
			want: "json string",
		},
		{
			name: "json object",
			raw:  json.RawMessage(`{"key":"value"}`),
			want: `{"key":"value"}`,
		},
		{
			name: "structured value",
			raw: map[string]any{
				"count": 1,
			},
			want: `{"count":1}`,
		},
		{
			name:    "unsupported value",
			raw:     math.Inf(1),
			wantErr: true,
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := toolRawOutputText(test.raw)
			if test.wantErr {
				require.ErrorContains(t, err, "marshal tool call raw output")
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}

func TestToolResultContentFallsBackToStructuredContent(t *testing.T) {
	t.Parallel()

	content := []acpsdk.ToolCallContent{
		{
			Content: &acpsdk.ToolCallContentContent{
				Content: acpsdk.TextBlock("fallback text"),
			},
		},
		acpsdk.ToolDiffContent("notes.txt", "new content", "old content"),
	}
	got, err := toolResultContent("", true, content)
	require.NoError(t, err)
	require.Contains(t, got, "fallback text")
	require.Contains(t, got, "notes.txt")

	got, err = toolResultContent(math.Inf(1), true, content)
	require.Empty(t, got)
	require.ErrorContains(t, err, "marshal tool call raw output")
}

func TestSessionUpdateTranslatorRejectsMalformedToolUpdates(t *testing.T) {
	t.Parallel()

	translator := newSessionUpdateTranslator("invocation-1", "agent")
	events, err := translator.toolCallEvent(nil)
	require.NoError(t, err)
	require.Empty(t, events)
	events, err = translator.toolCallUpdateEvent(nil)
	require.NoError(t, err)
	require.Empty(t, events)

	_, err = translator.toolCallEvent(&acpsdk.SessionUpdateToolCall{
		ToolCallId: "tool-1",
		RawInput:   func() {},
	})
	require.ErrorContains(t, err, "marshal tool call input")

	_, err = translator.toolCallUpdateEvent(&acpsdk.SessionToolCallUpdate{
		ToolCallId: "tool-2",
		RawInput:   func() {},
	})
	require.ErrorContains(t, err, "marshal tool call update input")
}

func TestEmitTerminalErrorRedactsRPCDataFromLogs(t *testing.T) {
	logs := captureACPErrorLogs(t)
	acpAgent := &ACPAgent{config: processConfig{Name: "test-agent"}}
	invocation := &agent.Invocation{InvocationID: "invocation-1"}
	out := make(chan *event.Event, 1)
	requestErr := &acpsdk.RequestError{
		Code:    -32603,
		Message: "prompt failed",
		Data:    map[string]any{"api_key": helperSensitiveAuthData},
	}

	acpAgent.emitTerminalError(
		context.Background(),
		invocation,
		nil,
		out,
		requestErr,
	)

	require.Contains(t, logs.String(), "rpc error (code -32603, message prompt failed)")
	require.NotContains(t, logs.String(), helperSensitiveAuthData)
	select {
	case evt := <-out:
		require.NotNil(t, evt.Error)
		require.Contains(t, evt.Error.Message, helperSensitiveAuthData)
	default:
		t.Fatal("terminal error event was not emitted")
	}
}
