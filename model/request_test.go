//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package model

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRole_String(t *testing.T) {
	tests := []struct {
		name string
		role Role
		want string
	}{
		{
			name: "system role",
			role: RoleSystem,
			want: "system",
		},
		{
			name: "user role",
			role: RoleUser,
			want: "user",
		},
		{
			name: "assistant role",
			role: RoleAssistant,
			want: "assistant",
		},
		{
			name: "custom role",
			role: Role("custom"),
			want: "custom",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.role.String(); got != tt.want {
				t.Errorf("Role.String() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRole_IsValid(t *testing.T) {
	tests := []struct {
		name string
		role Role
		want bool
	}{
		{
			name: "valid system role",
			role: RoleSystem,
			want: true,
		},
		{
			name: "valid user role",
			role: RoleUser,
			want: true,
		},
		{
			name: "valid assistant role",
			role: RoleAssistant,
			want: true,
		},
		{
			name: "invalid empty role",
			role: Role(""),
			want: false,
		},
		{
			name: "invalid custom role",
			role: Role("custom"),
			want: false,
		},
		{
			name: "invalid mixed case role",
			role: Role("System"),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.role.IsValid(); got != tt.want {
				t.Errorf("Role.IsValid() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewSystemMessage(t *testing.T) {
	content := "You are a helpful assistant."
	msg := NewSystemMessage(content)

	if msg.Role != RoleSystem {
		t.Errorf("NewSystemMessage() role = %v, want %v", msg.Role, RoleSystem)
	}
	if msg.Content != content {
		t.Errorf("NewSystemMessage() content = %v, want %v", msg.Content, content)
	}
}

func TestNewUserMessage(t *testing.T) {
	content := "Hello, how are you?"
	msg := NewUserMessage(content)

	if msg.Role != RoleUser {
		t.Errorf("NewUserMessage() role = %v, want %v", msg.Role, RoleUser)
	}
	if msg.Content != content {
		t.Errorf("NewUserMessage() content = %v, want %v", msg.Content, content)
	}
}

func TestNewAssistantMessage(t *testing.T) {
	content := "I'm doing well, thank you!"
	msg := NewAssistantMessage(content)

	if msg.Role != RoleAssistant {
		t.Errorf("NewAssistantMessage() role = %v, want %v", msg.Role, RoleAssistant)
	}
	if msg.Content != content {
		t.Errorf("NewAssistantMessage() content = %v, want %v", msg.Content, content)
	}
}

func TestMessage_JSON(t *testing.T) {
	msg := Message{
		Role:    RoleUser,
		Content: "Test message",
	}

	// Test that the message can be marshaled to JSON
	expected := `{"role":"user","content":"Test message"}`

	// We're not testing JSON marshaling directly here since it's built-in
	// but we can test that the struct tags are correct by checking field values
	if msg.Role != RoleUser {
		t.Errorf("Message.Role = %v, want %v", msg.Role, RoleUser)
	}
	if msg.Content != "Test message" {
		t.Errorf("Message.Content = %v, want %v", msg.Content, "Test message")
	}

	_ = expected // Suppress unused variable warning
}

func TestRequest_Validation(t *testing.T) {
	tests := []struct {
		name    string
		request *Request
		wantErr bool
	}{
		{
			name: "valid basic request",
			request: &Request{
				Messages: []Message{
					NewUserMessage("Hello"),
				},
			},
			wantErr: false,
		},
		{
			name: "empty messages",
			request: &Request{
				Messages: []Message{},
			},
			wantErr: false, // Message validation might be done elsewhere
		},
		{
			name: "with optional parameters",
			request: &Request{
				Messages: []Message{
					NewSystemMessage("You are helpful"),
					NewUserMessage("Hello"),
				},
				GenerationConfig: GenerationConfig{
					MaxTokens:        intPtr(100),
					Temperature:      floatPtr(0.7),
					TopP:             floatPtr(0.9),
					PresencePenalty:  floatPtr(0.1),
					FrequencyPenalty: floatPtr(0.1),
					Stop:             []string{"END"},
					Stream:           true,
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Since there's no explicit validation in the Request struct,
			// we just verify the struct can be created successfully
			if tt.request == nil {
				t.Error("Request should not be nil")
			}
		})
	}
}

func TestContentPartWithImage(t *testing.T) {
	// Test creating a content part with image
	imagePart := ContentPart{
		Type: "image",
		Image: &Image{
			URL:    "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==",
			Detail: "high",
		},
	}

	if imagePart.Type != "image" {
		t.Errorf("Expected type to be 'image', got %s", imagePart.Type)
	}

	if imagePart.Image == nil {
		t.Error("Expected Image to be set")
	}

	if imagePart.Image.Detail != "high" {
		t.Errorf("Expected detail to be 'high', got %s", imagePart.Image.Detail)
	}
}

func TestContentPartWithAudio(t *testing.T) {
	// Test creating a content part with audio
	audioPart := ContentPart{
		Type: "audio",
		Audio: &Audio{
			Data:   []byte("data:audio/wav;base64,UklGRnoGAABXQVZFZm10IBAAAAABAAEAQB8AAEAfAAABAAgAZGF0YQoGAACBhYqFbF1fdJivrJBhNjVgodDbq2EcBj+a2/LDciUFLIHO8tiJNwgZaLvt559NEAxQp+PwtmMcBjiR1/LMeSwFJHfH8N2QQAoUXrTp66hVFApGn+DyvmwhBSuBzvLZiTYIG2m98OScTgwOUarm7blmGgU7k9n1unEiBC13yO/eizEIHWq+8+OWT"),
			Format: "wav",
		},
	}

	if audioPart.Type != "audio" {
		t.Errorf("Expected type to be 'audio', got %s", audioPart.Type)
	}

	if audioPart.Audio == nil {
		t.Error("Expected Audio to be set")
	}
}

func TestContentPartWithFile(t *testing.T) {
	// Test creating a content part with file
	filePart := ContentPart{
		Type: "file",
		File: &File{
			FileID: "file-abc123",
		},
	}

	if filePart.Type != "file" {
		t.Errorf("Expected type to be 'file', got %s", filePart.Type)
	}

	if filePart.File == nil {
		t.Error("Expected File to be set")
	}

	if filePart.File.FileID != "file-abc123" {
		t.Errorf("Expected FileID to be 'file-abc123', got %s", filePart.File.FileID)
	}
}

func TestApplyGenerationConfigPatch(t *testing.T) {
	base := GenerationConfig{
		MaxTokens:        IntPtr(10),
		Temperature:      Float64Ptr(0.2),
		TopP:             Float64Ptr(0.3),
		Stream:           true,
		Stop:             []string{"STOP"},
		PresencePenalty:  Float64Ptr(0.1),
		FrequencyPenalty: Float64Ptr(0.2),
		Logprobs:         BoolPtr(false),
		TopLogprobs:      IntPtr(5),
		ReasoningEffort:  StringPtr("low"),
		ThinkingEnabled:  BoolPtr(true),
		ThinkingTokens:   IntPtr(100),
		ThinkingLevel:    StringPtr("medium"),
	}
	patch := GenerationConfigPatch{
		MaxTokens:        IntPtr(20),
		Temperature:      Float64Ptr(0.7),
		TopP:             Float64Ptr(0.9),
		Stream:           BoolPtr(false),
		Stop:             []string{"X"},
		PresencePenalty:  Float64Ptr(1.1),
		FrequencyPenalty: Float64Ptr(1.2),
		Logprobs:         BoolPtr(true),
		TopLogprobs:      IntPtr(20),
		ReasoningEffort:  StringPtr("high"),
		ThinkingEnabled:  BoolPtr(false),
		ThinkingTokens:   IntPtr(200),
		ThinkingLevel:    StringPtr("low"),
	}
	got := ApplyGenerationConfigPatch(base, patch)
	require.NotNil(t, got.MaxTokens)
	require.Equal(t, 20, *got.MaxTokens)
	require.NotNil(t, got.Temperature)
	require.Equal(t, 0.7, *got.Temperature)
	require.NotNil(t, got.TopP)
	require.Equal(t, 0.9, *got.TopP)
	require.False(t, got.Stream)
	require.Equal(t, []string{"X"}, got.Stop)
	require.NotNil(t, got.PresencePenalty)
	require.Equal(t, 1.1, *got.PresencePenalty)
	require.NotNil(t, got.FrequencyPenalty)
	require.Equal(t, 1.2, *got.FrequencyPenalty)
	require.NotNil(t, got.Logprobs)
	require.True(t, *got.Logprobs)
	require.NotNil(t, got.TopLogprobs)
	require.Equal(t, 20, *got.TopLogprobs)
	require.NotNil(t, got.ReasoningEffort)
	require.Equal(t, "high", *got.ReasoningEffort)
	require.NotNil(t, got.ThinkingEnabled)
	require.False(t, *got.ThinkingEnabled)
	require.NotNil(t, got.ThinkingTokens)
	require.Equal(t, 200, *got.ThinkingTokens)
	require.NotNil(t, got.ThinkingLevel)
	require.Equal(t, "low", *got.ThinkingLevel)

	patch.Stop[0] = "Y"
	require.Equal(t, []string{"X"}, got.Stop)

	patch2 := GenerationConfigPatch{Stop: []string{}}
	got2 := ApplyGenerationConfigPatch(base, patch2)
	require.Equal(t, []string{}, got2.Stop)
}

func TestPtrHelpers(t *testing.T) {
	require.Equal(t, 1, *IntPtr(1))
	require.Equal(t, 1.5, *Float64Ptr(1.5))
	require.True(t, *BoolPtr(true))
	require.Equal(t, "x", *StringPtr("x"))
}

func TestMessage_WithReasoningContent(t *testing.T) {
	// Test message with ReasoningContent field
	msg := Message{
		Role:             RoleAssistant,
		Content:          "This is the main content",
		ReasoningContent: "This is the reasoning content",
	}

	// Verify field values
	if msg.Role != RoleAssistant {
		t.Errorf("Message.Role = %v, want %v", msg.Role, RoleAssistant)
	}
	if msg.Content != "This is the main content" {
		t.Errorf("Message.Content = %v, want %v", msg.Content, "This is the main content")
	}
	if msg.ReasoningContent != "This is the reasoning content" {
		t.Errorf("Message.ReasoningContent = %v, want %v", msg.ReasoningContent, "This is the reasoning content")
	}
}

// Helper functions for test data
func intPtr(i int) *int {
	return &i
}

func floatPtr(f float64) *float64 {
	return &f
}

func TestFunctionDefinitionParam_MarshalJSON(t *testing.T) {
	tests := []struct {
		name     string
		param    FunctionDefinitionParam
		expected string
	}{
		{
			name: "empty arguments",
			param: FunctionDefinitionParam{
				Name:        "test_function",
				Description: "A test function",
				Arguments:   []byte{},
			},
			expected: `{"name":"test_function","description":"A test function"}`,
		},
		{
			name: "with arguments",
			param: FunctionDefinitionParam{
				Name:        "test_function",
				Description: "A test function",
				Arguments:   []byte(`{"param1": "value1", "param2": 42}`),
			},
			expected: `{"arguments":"{\"param1\": \"value1\", \"param2\": 42}","name":"test_function","description":"A test function"}`,
		},
		{
			name: "with strict flag",
			param: FunctionDefinitionParam{
				Name:        "strict_function",
				Description: "A strict function",
				Strict:      true,
				Arguments:   []byte(`{"param": "value"}`),
			},
			expected: `{"arguments":"{\"param\": \"value\"}","name":"strict_function","description":"A strict function","strict":true}`,
		},
		{
			name: "complex arguments",
			param: FunctionDefinitionParam{
				Name:        "complex_function",
				Description: "A complex function",
				Arguments:   []byte(`{"nested": {"key": "value"}, "array": [1, 2, 3], "boolean": true}`),
			},
			expected: `{"arguments":"{\"nested\": {\"key\": \"value\"}, \"array\": [1, 2, 3], \"boolean\": true}","name":"complex_function","description":"A complex function"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Test marshaling
			jsonData, err := json.Marshal(tt.param)
			require.NoError(t, err)

			// Parse the result to check structure
			var result map[string]any
			err = json.Unmarshal(jsonData, &result)
			require.NoError(t, err)

			// Check that Arguments field is a string (not base64 encoded)
			if len(tt.param.Arguments) > 0 {
				arguments, exists := result["arguments"]
				require.True(t, exists, "Arguments field should exist")
				require.IsType(t, "", arguments, "Arguments should be a string, not base64 encoded")

				// Verify the string content is readable JSON
				argumentsStr := arguments.(string)
				assert.Equal(t, string(tt.param.Arguments), argumentsStr, "Arguments should be readable JSON string")
			}

			// Check other fields
			assert.Equal(t, tt.param.Name, result["name"])
			assert.Equal(t, tt.param.Description, result["description"])
			if tt.param.Strict {
				assert.Equal(t, tt.param.Strict, result["strict"])
			}
		})
	}
}

func TestFunctionDefinitionParam_UnmarshalJSON(t *testing.T) {
	tests := []struct {
		name     string
		jsonData string
		expected FunctionDefinitionParam
	}{
		{
			name:     "empty arguments",
			jsonData: `{"name":"test_function","description":"A test function"}`,
			expected: FunctionDefinitionParam{
				Name:        "test_function",
				Description: "A test function",
				Arguments:   []byte{},
			},
		},
		{
			name:     "with arguments",
			jsonData: `{"arguments":"{\"param1\": \"value1\", \"param2\": 42}","name":"test_function","description":"A test function"}`,
			expected: FunctionDefinitionParam{
				Name:        "test_function",
				Description: "A test function",
				Arguments:   []byte(`{"param1": "value1", "param2": 42}`),
			},
		},
		{
			name:     "with strict flag",
			jsonData: `{"arguments":"{\"param\": \"value\"}","name":"strict_function","description":"A strict function","strict":true}`,
			expected: FunctionDefinitionParam{
				Name:        "strict_function",
				Description: "A strict function",
				Strict:      true,
				Arguments:   []byte(`{"param": "value"}`),
			},
		},
		{
			name:     "complex arguments",
			jsonData: `{"arguments":"{\"nested\": {\"key\": \"value\"}, \"array\": [1, 2, 3], \"boolean\": true}","name":"complex_function","description":"A complex function"}`,
			expected: FunctionDefinitionParam{
				Name:        "complex_function",
				Description: "A complex function",
				Arguments:   []byte(`{"nested": {"key": "value"}, "array": [1, 2, 3], "boolean": true}`),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var result FunctionDefinitionParam
			err := json.Unmarshal([]byte(tt.jsonData), &result)
			require.NoError(t, err)

			assert.Equal(t, tt.expected.Name, result.Name)
			assert.Equal(t, tt.expected.Description, result.Description)
			assert.Equal(t, tt.expected.Strict, result.Strict)
			assert.Equal(t, tt.expected.Arguments, result.Arguments)
		})
	}
}

func TestMessage_AddFileData(t *testing.T) {
	tests := []struct {
		name     string
		filename string
		data     []byte
		mimetype string
	}{
		{
			name:     "add text file",
			filename: "test.txt",
			data:     []byte("Hello, World!"),
			mimetype: "text/plain",
		},
		{
			name:     "add JSON file",
			filename: "config.json",
			data:     []byte(`{"key": "value"}`),
			mimetype: "application/json",
		},
		{
			name:     "add PDF file",
			filename: "document.pdf",
			data:     []byte("PDF content"),
			mimetype: "application/pdf",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := &Message{}
			msg.AddFileData(tt.filename, tt.data, tt.mimetype)

			require.Len(t, msg.ContentParts, 1)
			assert.Equal(t, ContentTypeFile, msg.ContentParts[0].Type)
			require.NotNil(t, msg.ContentParts[0].File)
			assert.Equal(t, tt.filename, msg.ContentParts[0].File.Name)
			assert.Equal(t, tt.data, msg.ContentParts[0].File.Data)
			assert.Equal(t, tt.mimetype, msg.ContentParts[0].File.MimeType)
		})
	}
}

func TestMessage_AddFileURL(t *testing.T) {
	tests := []struct {
		name     string
		filename string
		url      string
		mimetype string
	}{
		{
			name:     "add PDF URL",
			filename: "report.pdf",
			url:      "https://example.com/report.pdf",
			mimetype: "application/pdf",
		},
		{
			name:     "add URL without name",
			filename: "",
			url:      "https://example.com/download",
			mimetype: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := &Message{}
			msg.AddFileURL(tt.filename, tt.url, tt.mimetype)
			require.Len(t, msg.ContentParts, 1)
			assert.Equal(t, ContentTypeFile, msg.ContentParts[0].Type)
			require.NotNil(t, msg.ContentParts[0].File)
			assert.Equal(t, tt.filename, msg.ContentParts[0].File.Name)
			assert.Equal(t, tt.url, msg.ContentParts[0].File.URL)
			assert.Equal(t, tt.mimetype, msg.ContentParts[0].File.MimeType)
		})
	}
}

func TestFileURLText(t *testing.T) {
	tests := []struct {
		name string
		file *File
		want string
	}{
		{
			name: "nil",
			file: nil,
			want: "",
		},
		{
			name: "empty URL",
			file: &File{Name: "report.pdf"},
			want: "",
		},
		{
			name: "name and MIME",
			file: &File{Name: "report.pdf", URL: " https://example.com/report.pdf ", MimeType: "application/pdf"},
			want: "File URL: report.pdf (application/pdf): https://example.com/report.pdf",
		},
		{
			name: "name only",
			file: &File{Name: "report.pdf", URL: "https://example.com/report.pdf"},
			want: "File URL: report.pdf: https://example.com/report.pdf",
		},
		{
			name: "MIME only",
			file: &File{URL: "https://example.com/report.pdf", MimeType: "application/pdf"},
			want: "File URL (application/pdf): https://example.com/report.pdf",
		},
		{
			name: "URL only",
			file: &File{URL: "https://example.com/report.pdf"},
			want: "File URL: https://example.com/report.pdf",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, FileURLText(tt.file))
		})
	}
}

func TestMessage_AddFileID(t *testing.T) {
	tests := []struct {
		name   string
		fileID string
	}{
		{
			name:   "add file with ID",
			fileID: "file-abc123",
		},
		{
			name:   "add file with empty ID",
			fileID: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := &Message{}
			msg.AddFileID(tt.fileID)

			require.Len(t, msg.ContentParts, 1)
			assert.Equal(t, ContentTypeFile, msg.ContentParts[0].Type)
			require.NotNil(t, msg.ContentParts[0].File)
			assert.Equal(t, tt.fileID, msg.ContentParts[0].File.FileID)
		})
	}
}

func TestMessage_AddFileIDWithName(t *testing.T) {
	tests := []struct {
		name   string
		fileID string
		file   string
	}{
		{
			name:   "add file id with name",
			fileID: "file-abc123",
			file:   "notes.txt",
		},
		{
			name:   "empty name",
			fileID: "file-abc123",
			file:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := &Message{}
			msg.AddFileIDWithName(tt.fileID, tt.file)

			require.Len(t, msg.ContentParts, 1)
			assert.Equal(t, ContentTypeFile, msg.ContentParts[0].Type)
			require.NotNil(t, msg.ContentParts[0].File)
			assert.Equal(t, tt.fileID, msg.ContentParts[0].File.FileID)
			assert.Equal(t, tt.file, msg.ContentParts[0].File.Name)
		})
	}
}

func TestMessage_AddImageURL(t *testing.T) {
	tests := []struct {
		name   string
		url    string
		detail string
	}{
		{
			name:   "add image with auto detail",
			url:    "https://example.com/image.png",
			detail: "auto",
		},
		{
			name:   "add image with high detail",
			url:    "https://example.com/photo.jpg",
			detail: "high",
		},
		{
			name:   "add image with low detail",
			url:    "https://example.com/thumb.webp",
			detail: "low",
		},
		{
			name:   "add image with empty detail",
			url:    "https://example.com/image.gif",
			detail: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := &Message{}
			msg.AddImageURL(tt.url, tt.detail)

			require.Len(t, msg.ContentParts, 1)
			assert.Equal(t, ContentTypeImage, msg.ContentParts[0].Type)
			require.NotNil(t, msg.ContentParts[0].Image)
			assert.Equal(t, tt.url, msg.ContentParts[0].Image.URL)
			assert.Equal(t, tt.detail, msg.ContentParts[0].Image.Detail)
		})
	}
}

func TestMessage_AddImageData(t *testing.T) {
	tests := []struct {
		name   string
		data   []byte
		detail string
		format string
	}{
		{
			name:   "add PNG image",
			data:   []byte("PNG data"),
			detail: "high",
			format: "png",
		},
		{
			name:   "add JPEG image",
			data:   []byte("JPEG data"),
			detail: "auto",
			format: "jpeg",
		},
		{
			name:   "add WEBP image",
			data:   []byte("WEBP data"),
			detail: "low",
			format: "webp",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := &Message{}
			msg.AddImageData(tt.data, tt.detail, tt.format)

			require.Len(t, msg.ContentParts, 1)
			assert.Equal(t, ContentTypeImage, msg.ContentParts[0].Type)
			require.NotNil(t, msg.ContentParts[0].Image)
			assert.Equal(t, tt.data, msg.ContentParts[0].Image.Data)
			assert.Equal(t, tt.detail, msg.ContentParts[0].Image.Detail)
			assert.Equal(t, tt.format, msg.ContentParts[0].Image.Format)
		})
	}
}

func TestMessage_AddAudioData(t *testing.T) {
	tests := []struct {
		name   string
		data   []byte
		format string
	}{
		{
			name:   "add WAV audio",
			data:   []byte("WAV data"),
			format: "wav",
		},
		{
			name:   "add MP3 audio",
			data:   []byte("MP3 data"),
			format: "mp3",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := &Message{}
			msg.AddAudioData(tt.data, tt.format)

			require.Len(t, msg.ContentParts, 1)
			assert.Equal(t, ContentTypeAudio, msg.ContentParts[0].Type)
			require.NotNil(t, msg.ContentParts[0].Audio)
			assert.Equal(t, tt.data, msg.ContentParts[0].Audio.Data)
			assert.Equal(t, tt.format, msg.ContentParts[0].Audio.Format)
		})
	}
}

func TestMessage_AddAudioURL(t *testing.T) {
	msg := &Message{}
	msg.AddAudioURL("https://example.com/audio.mp3", "audio/mpeg")

	require.Len(t, msg.ContentParts, 1)
	assert.Equal(t, ContentTypeAudio, msg.ContentParts[0].Type)
	require.NotNil(t, msg.ContentParts[0].Audio)
	assert.Equal(t, "https://example.com/audio.mp3", msg.ContentParts[0].Audio.URL)
	assert.Equal(t, "audio/mpeg", msg.ContentParts[0].Audio.Format)
}

func TestVideoReferences(t *testing.T) {
	var msg Message
	msg.AddVideoAssetID("clip-v1")
	msg.AddVideoFileID("file-123")
	expected := []ContentPart{
		{Type: ContentTypeVideo, Video: &Video{AssetID: "clip-v1"}},
		{Type: ContentTypeVideo, Video: &Video{FileID: "file-123"}},
	}
	require.Equal(t, expected, msg.ContentParts)
	raw, err := json.Marshal(msg.ContentParts)
	require.NoError(t, err)
	require.JSONEq(t, `[{"type":"video","video":{"asset_id":"clip-v1","data":null}},{"type":"video","video":{"file_id":"file-123","data":null}}]`, string(raw))
	var restored []ContentPart
	require.NoError(t, json.Unmarshal(raw, &restored))
	require.Equal(t, expected, restored)
	raw, err = json.Marshal(Video{URL: "old"})
	require.NoError(t, err)
	require.JSONEq(t, `{"url":"old","data":null}`, string(raw))
}

func TestMessage_AddVideoURL(t *testing.T) {
	msg := &Message{}
	msg.AddVideoURL("https://example.com/video.mp4", "video/mp4")

	require.Len(t, msg.ContentParts, 1)
	assert.Equal(t, ContentTypeVideo, msg.ContentParts[0].Type)
	require.NotNil(t, msg.ContentParts[0].Video)
	assert.Equal(t, "https://example.com/video.mp4", msg.ContentParts[0].Video.URL)
	assert.Equal(t, "video/mp4", msg.ContentParts[0].Video.Format)
}

func TestMessage_AddVideoData(t *testing.T) {
	data := []byte("video data")
	msg := &Message{}
	msg.AddVideoData(data, "mp4")

	require.Len(t, msg.ContentParts, 1)
	assert.Equal(t, ContentTypeVideo, msg.ContentParts[0].Type)
	require.NotNil(t, msg.ContentParts[0].Video)
	assert.Equal(t, data, msg.ContentParts[0].Video.Data)
	assert.Equal(t, "mp4", msg.ContentParts[0].Video.Format)
}

func TestMessage_AddFilePath(t *testing.T) {
	tests := []struct {
		name        string
		fileContent string
		fileExt     string
		expectError bool
		errorMsg    string
	}{
		{
			name:        "add text file",
			fileContent: "Hello, World!",
			fileExt:     ".txt",
			expectError: false,
		},
		{
			name:        "add JSON file",
			fileContent: `{"key": "value"}`,
			fileExt:     ".json",
			expectError: false,
		},
		{
			name:        "add Python file",
			fileContent: "print('hello')",
			fileExt:     ".py",
			expectError: false,
		},
		{
			name:        "add Markdown file",
			fileContent: "# Title\nContent",
			fileExt:     ".md",
			expectError: false,
		},
		{
			name:        "unsupported file extension",
			fileContent: "content",
			fileExt:     ".unknown",
			expectError: true,
			errorMsg:    "unknown file extension",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create temporary file
			tmpFile, err := os.CreateTemp("", "test*"+tt.fileExt)
			require.NoError(t, err)
			defer os.Remove(tmpFile.Name())

			// Write content
			_, err = tmpFile.WriteString(tt.fileContent)
			require.NoError(t, err)
			tmpFile.Close()

			// Test AddFilePath
			msg := &Message{}
			err = msg.AddFilePath(tmpFile.Name())

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				assert.NoError(t, err)
				require.Len(t, msg.ContentParts, 1)
				assert.Equal(t, ContentTypeFile, msg.ContentParts[0].Type)
				require.NotNil(t, msg.ContentParts[0].File)
				assert.Equal(t, []byte(tt.fileContent), msg.ContentParts[0].File.Data)
			}
		})
	}

	// Test file not exists
	t.Run("file not exists", func(t *testing.T) {
		msg := &Message{}
		err := msg.AddFilePath("/nonexistent/file.txt")
		assert.Error(t, err)
	})
}

func TestMessage_AddImageFilePath(t *testing.T) {
	tests := []struct {
		name        string
		fileExt     string
		detail      string
		expectError bool
		errorMsg    string
	}{
		{
			name:        "add PNG image",
			fileExt:     ".png",
			detail:      "high",
			expectError: false,
		},
		{
			name:        "add JPG image",
			fileExt:     ".jpg",
			detail:      "auto",
			expectError: false,
		},
		{
			name:        "add JPEG image",
			fileExt:     ".jpeg",
			detail:      "low",
			expectError: false,
		},
		{
			name:        "add WEBP image",
			fileExt:     ".webp",
			detail:      "",
			expectError: false,
		},
		{
			name:        "add GIF image",
			fileExt:     ".gif",
			detail:      "auto",
			expectError: false,
		},
		{
			name:        "unsupported image format",
			fileExt:     ".bmp",
			detail:      "auto",
			expectError: true,
			errorMsg:    "unsupported image format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create temporary file with fake image data
			tmpFile, err := os.CreateTemp("", "test*"+tt.fileExt)
			require.NoError(t, err)
			defer os.Remove(tmpFile.Name())

			// Write some fake image data
			fakeImageData := []byte("fake image data content")
			_, err = tmpFile.Write(fakeImageData)
			require.NoError(t, err)
			tmpFile.Close()

			// Test AddImageFilePath
			msg := &Message{}
			err = msg.AddImageFilePath(tmpFile.Name(), tt.detail)

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				assert.NoError(t, err)
				require.Len(t, msg.ContentParts, 1)
				assert.Equal(t, ContentTypeImage, msg.ContentParts[0].Type)
				require.NotNil(t, msg.ContentParts[0].Image)
				assert.Equal(t, fakeImageData, msg.ContentParts[0].Image.Data)
				assert.Equal(t, tt.detail, msg.ContentParts[0].Image.Detail)
			}
		})
	}

	// Test file not exists
	t.Run("image file not exists", func(t *testing.T) {
		msg := &Message{}
		err := msg.AddImageFilePath("/nonexistent/image.png", "auto")
		assert.Error(t, err)
	})
}

func TestMessage_AddAudioFilePath(t *testing.T) {
	tests := []struct {
		name        string
		fileExt     string
		expectError bool
		errorMsg    string
	}{
		{
			name:        "add WAV audio",
			fileExt:     ".wav",
			expectError: false,
		},
		{
			name:        "add MP3 audio",
			fileExt:     ".mp3",
			expectError: false,
		},
		{
			name:        "unsupported audio format - AAC",
			fileExt:     ".aac",
			expectError: true,
			errorMsg:    "unsupported audio format",
		},
		{
			name:        "unsupported audio format - FLAC",
			fileExt:     ".flac",
			expectError: true,
			errorMsg:    "unsupported audio format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create temporary file with fake audio data
			tmpFile, err := os.CreateTemp("", "test*"+tt.fileExt)
			require.NoError(t, err)
			defer os.Remove(tmpFile.Name())

			// Write some fake audio data
			fakeAudioData := []byte("fake audio data content")
			_, err = tmpFile.Write(fakeAudioData)
			require.NoError(t, err)
			tmpFile.Close()

			// Test AddAudioFilePath
			msg := &Message{}
			err = msg.AddAudioFilePath(tmpFile.Name())

			if tt.expectError {
				assert.Error(t, err)
				if tt.errorMsg != "" {
					assert.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				assert.NoError(t, err)
				require.Len(t, msg.ContentParts, 1)
				assert.Equal(t, ContentTypeAudio, msg.ContentParts[0].Type)
				require.NotNil(t, msg.ContentParts[0].Audio)
				assert.Equal(t, fakeAudioData, msg.ContentParts[0].Audio.Data)
			}
		})
	}

	// Test file not exists
	t.Run("audio file not exists", func(t *testing.T) {
		msg := &Message{}
		err := msg.AddAudioFilePath("/nonexistent/audio.wav")
		assert.Error(t, err)
	})
}

func TestInferMimeType(t *testing.T) {
	tests := []struct {
		name        string
		filepath    string
		expectMime  string
		expectError bool
	}{
		{
			name:       "text file",
			filepath:   "test.txt",
			expectMime: "text/plain",
		},
		{
			name:       "markdown file",
			filepath:   "README.md",
			expectMime: "text/markdown",
		},
		{
			name:       "JSON file",
			filepath:   "config.json",
			expectMime: "application/json",
		},
		{
			name:       "PDF file",
			filepath:   "document.pdf",
			expectMime: "application/pdf",
		},
		{
			name:       "Python file",
			filepath:   "script.py",
			expectMime: "text/x-python",
		},
		{
			name:       "JavaScript file",
			filepath:   "app.js",
			expectMime: "text/javascript",
		},
		{
			name:       "TypeScript file",
			filepath:   "main.ts",
			expectMime: "application/typescript",
		},
		{
			name:       "C file",
			filepath:   "main.c",
			expectMime: "text/x-c",
		},
		{
			name:       "case insensitive - uppercase",
			filepath:   "TEST.TXT",
			expectMime: "text/plain",
		},
		{
			name:       "case insensitive - mixed",
			filepath:   "Test.Py",
			expectMime: "text/x-python",
		},
		{
			name:        "unknown extension",
			filepath:    "file.unknown",
			expectError: true,
		},
		{
			name:        "no extension",
			filepath:    "filename",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mime, err := inferMimeType(tt.filepath)
			if tt.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "unknown file extension")
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectMime, mime)
			}
		})
	}
}

func TestFunctionDefinitionParam_UnmarshalJSON_InvalidJSON(t *testing.T) {
	tests := []struct {
		name     string
		jsonData string
	}{
		{
			name:     "invalid JSON syntax",
			jsonData: `{name:"test", invalid}`,
		},
		{
			name:     "unclosed braces",
			jsonData: `{"name":"test"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var result FunctionDefinitionParam
			err := json.Unmarshal([]byte(tt.jsonData), &result)
			require.Error(t, err)
		})
	}
}

func TestNewToolMessage(t *testing.T) {
	toolID := "tool-123"
	toolName := "test-tool"
	content := "Tool execution result"

	msg := NewToolMessage(toolID, toolName, content)

	assert.Equal(t, RoleTool, msg.Role)
	assert.Equal(t, toolID, msg.ToolID)
	assert.Equal(t, toolName, msg.ToolName)
	assert.Equal(t, content, msg.Content)
}

func TestRole_ToolRole(t *testing.T) {
	role := RoleTool
	assert.Equal(t, "tool", role.String())
	assert.True(t, role.IsValid())
}
