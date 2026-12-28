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
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	acpsdk "github.com/coder/acp-go-sdk"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	defaultTerminalEventTimeout = 500 * time.Millisecond
	defaultPromptCancelTimeout  = time.Second
)

var errPromptCancelUnconfirmed = errors.New("acpagent: prompt cancellation was not confirmed")

type promptResult struct {
	response acpsdk.PromptResponse
	err      error
}

func validatePromptMessage(message model.Message) error {
	hasContent := message.Content != ""
	for index, part := range message.ContentParts {
		switch part.Type {
		case model.ContentTypeText:
			if part.Text != nil && *part.Text != "" {
				hasContent = true
			}
		case model.ContentTypeImage, model.ContentTypeAudio:
			hasContent = true
		case model.ContentTypeFile:
			hasContent = true
			if part.File == nil {
				return fmt.Errorf("acpagent: content part %d has no file", index)
			}
			if strings.TrimSpace(part.File.URL) == "" && len(part.File.Data) == 0 {
				return fmt.Errorf(
					"acpagent: content part %d file has no URL or data",
					index,
				)
			}
		default:
			return fmt.Errorf(
				"acpagent: content part %d type %q is not supported",
				index,
				part.Type,
			)
		}
	}
	if !hasContent {
		return errors.New("acpagent: invocation prompt is empty")
	}
	return nil
}

func promptContentFromMessage(
	ctx context.Context,
	message model.Message,
	capabilities acpsdk.PromptCapabilities,
	inlineResourceMaxBytes int64,
) ([]acpsdk.ContentBlock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	blocks := make([]acpsdk.ContentBlock, 0, 1+len(message.ContentParts))
	if message.Content != "" {
		blocks = append(blocks, acpsdk.TextBlock(message.Content))
	}
	for index, part := range message.ContentParts {
		switch part.Type {
		case model.ContentTypeText:
			if part.Text != nil && *part.Text != "" {
				blocks = append(blocks, acpsdk.TextBlock(*part.Text))
			}
		case model.ContentTypeImage:
			if !capabilities.Image {
				warnUnsupportedPromptMedia(ctx, index, model.ContentTypeImage)
				continue
			}
			block, err := imagePromptBlock(index, part.Image)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		case model.ContentTypeAudio:
			if !capabilities.Audio {
				warnUnsupportedPromptMedia(ctx, index, model.ContentTypeAudio)
				continue
			}
			block, err := audioPromptBlock(index, part.Audio)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		case model.ContentTypeFile:
			if part.File == nil {
				return nil, fmt.Errorf("acpagent: content part %d has no file", index)
			}
			fileURL := strings.TrimSpace(part.File.URL)
			if fileURL != "" {
				name := part.File.Name
				if name == "" {
					name = fileURL
				}
				block := acpsdk.ResourceLinkBlock(name, fileURL)
				if part.File.MimeType != "" {
					mimeType := part.File.MimeType
					block.ResourceLink.MimeType = &mimeType
				}
				blocks = append(blocks, block)
				continue
			}
			if len(part.File.Data) == 0 {
				return nil, fmt.Errorf(
					"acpagent: content part %d file has no URL or data",
					index,
				)
			}
			if !capabilities.EmbeddedContext {
				warnUnsupportedInlineResource(ctx, index)
				continue
			}
			if inlineResourceMaxBytes == 0 ||
				int64(len(part.File.Data)) > inlineResourceMaxBytes {
				warnInlineResourceTooLarge(
					ctx,
					index,
					int64(len(part.File.Data)),
					inlineResourceMaxBytes,
				)
				continue
			}
			block, err := embeddedFilePromptBlock(index, part.File)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, block)
		default:
			return nil, fmt.Errorf(
				"acpagent: content part %d type %q is not supported",
				index,
				part.Type,
			)
		}
	}
	if len(blocks) == 0 {
		return nil, errors.New("acpagent: invocation prompt is empty")
	}
	return blocks, nil
}

func warnUnsupportedPromptMedia(
	ctx context.Context,
	index int,
	contentType model.ContentType,
) {
	warnContext(
		ctx,
		"acpagent: prompt media is not supported by agent",
		"content_part", index,
		"media_type", contentType,
	)
}

func warnUnsupportedInlineResource(ctx context.Context, index int) {
	warnContext(
		ctx,
		"acpagent: inline file resource is not supported by agent",
		"content_part", index,
		"capability", "embeddedContext",
	)
}

func warnInlineResourceTooLarge(
	ctx context.Context,
	index int,
	sizeBytes int64,
	maxBytes int64,
) {
	warnContext(
		ctx,
		"acpagent: inline file resource exceeds limit",
		"content_part", index,
		"size_bytes", sizeBytes,
		"max_bytes", maxBytes,
	)
}

func embeddedFilePromptBlock(index int, file *model.File) (acpsdk.ContentBlock, error) {
	if file == nil {
		return acpsdk.ContentBlock{}, fmt.Errorf("acpagent: content part %d has no file", index)
	}
	if len(file.Data) == 0 {
		return acpsdk.ContentBlock{}, fmt.Errorf(
			"acpagent: content part %d file content is empty",
			index,
		)
	}
	resource := acpsdk.EmbeddedResourceResource{}
	uri := promptInlineResourceURI(file.Name)
	mimeType := promptFileMIMEType(file.MimeType)
	if utf8.Valid(file.Data) && isTextResourceMIMEType(mimeType) {
		textResource := &acpsdk.TextResourceContents{
			Uri:  uri,
			Text: string(file.Data),
		}
		if mimeType != "" {
			textResource.MimeType = &mimeType
		}
		resource.TextResourceContents = textResource
	} else {
		blobResource := &acpsdk.BlobResourceContents{
			Uri:  uri,
			Blob: base64.StdEncoding.EncodeToString(file.Data),
		}
		if mimeType != "" {
			blobResource.MimeType = &mimeType
		}
		resource.BlobResourceContents = blobResource
	}
	return acpsdk.ResourceBlock(resource), nil
}

func promptInlineResourceURI(name string) string {
	name = strings.TrimSpace(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimLeft(name, "/")
	if name == "" {
		name = "attachment"
	}
	resourcePath := path.Clean("/" + name)
	if resourcePath == "/" {
		resourcePath = "/attachment"
	}
	return (&url.URL{Scheme: "file", Path: resourcePath}).String()
}

func promptFileMIMEType(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if mediaType, _, err := mime.ParseMediaType(value); err == nil {
		return strings.ToLower(mediaType)
	}
	return strings.ToLower(value)
}

func isTextResourceMIMEType(mediaType string) bool {
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/ecmascript",
		"application/graphql",
		"application/javascript",
		"application/json",
		"application/sql",
		"application/toml",
		"application/x-javascript",
		"application/x-ndjson",
		"application/x-yaml",
		"application/xml",
		"application/yaml":
		return true
	}
	return strings.HasSuffix(mediaType, "+json") ||
		strings.HasSuffix(mediaType, "+xml")
}

func imagePromptBlock(index int, image *model.Image) (acpsdk.ContentBlock, error) {
	if image == nil {
		return acpsdk.ContentBlock{}, fmt.Errorf("acpagent: content part %d has no image", index)
	}
	rawURL := strings.TrimSpace(image.URL)
	mediaType := promptMediaMIMEType(image.Format, model.ContentTypeImage)
	if rawURL != "" {
		data, dataURLMIMEType, isDataURL, err := decodePromptDataURL(rawURL)
		if err != nil {
			return acpsdk.ContentBlock{}, fmt.Errorf(
				"acpagent: content part %d image data URL: %w",
				index,
				err,
			)
		}
		if isDataURL {
			if mediaType == "" {
				mediaType = normalizePromptMediaMIMEType(
					dataURLMIMEType,
					model.ContentTypeImage,
				)
			}
			if mediaType == "" {
				mediaType = detectedPromptMediaMIMEType(data, model.ContentTypeImage)
			}
			if mediaType == "" {
				return acpsdk.ContentBlock{}, fmt.Errorf(
					"acpagent: content part %d image MIME type is empty",
					index,
				)
			}
			return acpsdk.ImageBlock(
				base64.StdEncoding.EncodeToString(data),
				mediaType,
			), nil
		}
		return promptMediaResourceLink(rawURL, mediaType), nil
	}
	if len(image.Data) == 0 {
		return acpsdk.ContentBlock{}, fmt.Errorf("acpagent: content part %d image content is empty", index)
	}
	if mediaType == "" {
		mediaType = detectedPromptMediaMIMEType(image.Data, model.ContentTypeImage)
	}
	if mediaType == "" {
		return acpsdk.ContentBlock{}, fmt.Errorf(
			"acpagent: content part %d image MIME type is empty",
			index,
		)
	}
	return acpsdk.ImageBlock(
		base64.StdEncoding.EncodeToString(image.Data),
		mediaType,
	), nil
}

func audioPromptBlock(index int, audio *model.Audio) (acpsdk.ContentBlock, error) {
	if audio == nil {
		return acpsdk.ContentBlock{}, fmt.Errorf("acpagent: content part %d has no audio", index)
	}
	rawURL := strings.TrimSpace(audio.URL)
	mediaType := promptMediaMIMEType(audio.Format, model.ContentTypeAudio)
	if rawURL != "" {
		data, dataURLMIMEType, isDataURL, err := decodePromptDataURL(rawURL)
		if err != nil {
			return acpsdk.ContentBlock{}, fmt.Errorf(
				"acpagent: content part %d audio data URL: %w",
				index,
				err,
			)
		}
		if isDataURL {
			if mediaType == "" {
				mediaType = normalizePromptMediaMIMEType(
					dataURLMIMEType,
					model.ContentTypeAudio,
				)
			}
			if mediaType == "" {
				mediaType = detectedPromptMediaMIMEType(data, model.ContentTypeAudio)
			}
			if mediaType == "" {
				return acpsdk.ContentBlock{}, fmt.Errorf(
					"acpagent: content part %d audio MIME type is empty",
					index,
				)
			}
			return acpsdk.AudioBlock(
				base64.StdEncoding.EncodeToString(data),
				mediaType,
			), nil
		}
		return promptMediaResourceLink(rawURL, mediaType), nil
	}
	if len(audio.Data) == 0 {
		return acpsdk.ContentBlock{}, fmt.Errorf("acpagent: content part %d audio content is empty", index)
	}
	if mediaType == "" {
		mediaType = detectedPromptMediaMIMEType(audio.Data, model.ContentTypeAudio)
	}
	if mediaType == "" {
		return acpsdk.ContentBlock{}, fmt.Errorf(
			"acpagent: content part %d audio MIME type is empty",
			index,
		)
	}
	return acpsdk.AudioBlock(
		base64.StdEncoding.EncodeToString(audio.Data),
		mediaType,
	), nil
}

func promptMediaResourceLink(rawURL, mediaType string) acpsdk.ContentBlock {
	block := acpsdk.ResourceLinkBlock(promptResourceName(rawURL), rawURL)
	if mediaType != "" {
		block.ResourceLink.MimeType = &mediaType
	}
	return block
}

func promptResourceName(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err == nil {
		if name := path.Base(parsed.Path); name != "." && name != "/" && name != "" {
			return name
		}
	}
	return rawURL
}

func promptMediaMIMEType(format string, contentType model.ContentType) string {
	value := strings.TrimSpace(format)
	if value == "" {
		return ""
	}
	if strings.Contains(value, "/") {
		if mediaType, _, err := mime.ParseMediaType(value); err == nil {
			return normalizePromptMediaMIMEType(mediaType, contentType)
		}
		return normalizePromptMediaMIMEType(value, contentType)
	}
	value = strings.TrimPrefix(strings.ToLower(value), ".")
	switch contentType {
	case model.ContentTypeImage:
		switch value {
		case "jpg", "jpeg":
			return "image/jpeg"
		case "svg":
			return "image/svg+xml"
		case "tif":
			return "image/tiff"
		default:
			return "image/" + value
		}
	case model.ContentTypeAudio:
		switch value {
		case "mp3", "mpeg":
			return "audio/mpeg"
		case "wave":
			return "audio/wav"
		case "m4a":
			return "audio/mp4"
		default:
			return "audio/" + value
		}
	default:
		return ""
	}
}

func normalizePromptMediaMIMEType(
	mediaType string,
	contentType model.ContentType,
) string {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	switch contentType {
	case model.ContentTypeImage:
		if mediaType == "image/jpg" {
			return "image/jpeg"
		}
	case model.ContentTypeAudio:
		if mediaType == "audio/mp3" {
			return "audio/mpeg"
		}
	}
	return mediaType
}

func detectedPromptMediaMIMEType(data []byte, contentType model.ContentType) string {
	mediaType := strings.ToLower(strings.TrimSpace(http.DetectContentType(data)))
	if !strings.HasPrefix(mediaType, string(contentType)+"/") {
		return ""
	}
	return mediaType
}

func decodePromptDataURL(raw string) ([]byte, string, bool, error) {
	if !strings.HasPrefix(strings.ToLower(raw), "data:") {
		return nil, "", false, nil
	}
	comma := strings.IndexByte(raw, ',')
	if comma < 0 {
		return nil, "", true, errors.New("missing comma")
	}
	header := raw[len("data:"):comma]
	parts := strings.Split(header, ";")
	mediaType := strings.TrimSpace(parts[0])
	isBase64 := false
	for _, part := range parts[1:] {
		if strings.EqualFold(strings.TrimSpace(part), "base64") {
			isBase64 = true
			break
		}
	}
	if !isBase64 {
		return nil, "", true, errors.New("payload is not base64 encoded")
	}
	payload := raw[comma+1:]
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(payload)
	}
	if err != nil {
		return nil, "", true, fmt.Errorf("decode base64 payload: %w", err)
	}
	return data, strings.ToLower(mediaType), true, nil
}

func (a *ACPAgent) runPrompt(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	content []acpsdk.ContentBlock,
	delivery *promptDelivery,
) {
	var terminalErr error
	// Report the terminal failure after cleanup so an unconfirmed outcome is
	// returned with its original cause instead of being reduced to a warning.
	defer func() {
		if terminalErr != nil {
			delivery.fail(terminalErr)
		}
		delivery.close()
	}()
	started := time.Now()
	fields := acpSessionLogFields(session)
	if invocation != nil {
		fields = append(fields, "invocation_id", invocation.InvocationID)
	}
	debugContext(
		ctx,
		"acpagent: prompt started",
		append(fields, "content_blocks", len(content))...,
	)
	session, err := a.acquirePromptSession(ctx, invocation, session)
	if err != nil {
		terminalErr = err
		return
	}
	defer session.releasePrompt()
	fields = acpSessionLogFields(session)
	if invocation != nil {
		fields = append(fields, "invocation_id", invocation.InvocationID)
	}

	turnCtx, cancel := context.WithCancel(ctx)
	promptCtx, promptCancel := promptRPCContext(ctx, session.process)
	turn := newActiveTurn(turnCtx, invocation, cancel)
	turns := session.process.activeTurns
	turns.set(session.id, turn)
	defer func() {
		turns.clear(session.id, turn)
		cancel()
	}()
	promptResults := make(chan promptResult, 1)
	promptStarted := false
	promptCompleted := false
	defer func() {
		if promptStarted && !promptCompleted {
			if err := a.cancelPromptAndWait(
				ctx,
				invocation,
				session,
				promptResults,
			); err != nil {
				terminalErr = errors.Join(terminalErr, err)
				warnContext(
					ctx,
					"acpagent: prompt cancellation cleanup failed",
					append(fields, "error", err)...,
				)
			}
		}
		promptCancel()
	}()
	cancelOverflowedPrompt := func(emitTerminal bool) {
		cancel()
		if emitTerminal {
			terminalErr = errSessionUpdateOverflow
		}
		if err := a.cancelPromptAndWait(
			ctx,
			invocation,
			session,
			promptResults,
		); err != nil {
			terminalErr = errors.Join(terminalErr, err)
			warnContext(
				ctx,
				"acpagent: overflow prompt cancellation cleanup failed",
				append(fields, "error", err)...,
			)
		}
		promptCompleted = true
	}

	call := metaCallFromInvocation(invocation)
	call.acpSessionID = string(session.id)
	meta, err := a.connections.providerMeta(
		turnCtx,
		call,
		MetaOperationSessionPrompt,
		MetaTargetRequest,
	)
	if err != nil {
		terminalErr = err
		return
	}
	if a.connections.metaProvider != nil {
		// Recheck storage if metadata resolution introduced another callback
		// after the prompt gate's validation.
		_, sessionID, err := a.readPersistedSession(ctx, invocation, session.key, session.workspace)
		if err != nil {
			terminalErr = err
			return
		}
		if sessionID != session.id {
			terminalErr = ErrSessionInstanceChanged
			return
		}
	}
	if err := ctx.Err(); err != nil {
		terminalErr = err
		return
	}
	// A metadata provider may block while another acquisition retires this
	// binding. Do not dispatch a prompt on the binding after it is retired.
	if !a.promptBindingCurrent(session) {
		terminalErr = errSessionRetired
		return
	}
	promptStarted = true
	go func() {
		response, err := session.process.connection.Prompt(promptCtx, acpsdk.PromptRequest{
			SessionId: session.id,
			Prompt:    content,
			Meta:      meta,
		})
		promptResults <- promptResult{response: response, err: err}
	}()

	translator := newSessionUpdateTranslator(
		invocation.InvocationID,
		a.config.Name,
	)
	for {
		select {
		case <-ctx.Done():
			terminalErr = promptContextError(ctx)
			return
		case <-turn.overflowed():
			cancelOverflowedPrompt(true)
			return
		case notification := <-turn.updates:
			updates, err := translator.translate(notification)
			if err != nil {
				terminalErr = err
				return
			}
			for _, update := range updates {
				delivery.update(update)
			}
		case result := <-promptResults:
			promptCompleted = true
			if isUnknownSessionError(result.err) {
				a.sessions.remove(session.key, session)
			}
			if ctx.Err() != nil {
				terminalErr = promptContextError(ctx)
				return
			}
			if a.drainPromptResultUpdates(
				turn,
				translator,
				delivery,
			) {
				return
			}
			if result.err != nil {
				terminalErr = result.err
				if ctx.Err() == nil {
					if processErr := session.process.failureWithin(
						200 * time.Millisecond,
					); processErr != nil {
						terminalErr = processErr
					}
				}
				if turnErr := turn.failureError(); turnErr != nil {
					terminalErr = turnErr
				}
				return
			}
			a.connections.observerMeta(
				ctx,
				call,
				MetaOperationSessionPrompt,
				MetaSourceResponse,
				result.response.Meta,
			)
			final := translator.finalEvent(result.response)
			delivery.complete(final)
			completionFields := append(
				fields,
				"duration", time.Since(started),
				"stop_reason", string(result.response.StopReason),
				"text_bytes", len(translator.text.String()),
				"reasoning_bytes", len(translator.reasoning.String()),
				"tool_count", len(translator.tools),
			)
			if result.response.Usage != nil {
				completionFields = append(
					completionFields,
					"input_tokens", result.response.Usage.InputTokens,
					"output_tokens", result.response.Usage.OutputTokens,
					"total_tokens", result.response.Usage.TotalTokens,
				)
			}
			debugContext(ctx, "acpagent: prompt completed", completionFields...)
			return
		}
	}
}

func (a *ACPAgent) drainPromptResultUpdates(
	turn *activeTurn,
	translator *sessionUpdateTranslator,
	delivery *promptDelivery,
) bool {
	for {
		select {
		case notification := <-turn.updates:
			updates, err := translator.translate(notification)
			if err != nil {
				delivery.fail(err)
				return true
			}
			for _, update := range updates {
				delivery.update(update)
			}
		default:
			if turn.hasOverflowed() {
				delivery.fail(errSessionUpdateOverflow)
				return true
			}
			return false
		}
	}
}

func (a *ACPAgent) acquirePromptSession(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
) (*acpSession, error) {
	const maxAttempts = 2
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err := session.acquirePrompt(ctx)
		if err == nil {
			if a.promptBindingCurrent(session) {
				if err := a.validatePromptWorkspace(ctx, invocation, session); err != nil {
					session.releasePrompt()
					return nil, err
				}
				// The invocation can become stale while waiting for the prompt
				// gate or resolving its workspace. Check storage before dispatch.
				_, sessionID, err := a.readPersistedSession(ctx, invocation, session.key, session.workspace)
				if err == nil && (!sameACPSession(session, invocation.Session) || sessionID != session.id) {
					err = ErrSessionInstanceChanged
				}
				if err != nil {
					session.releasePrompt()
					return nil, err
				}
				// Workspace and storage callbacks can outlive the binding.
				if a.promptBindingCurrent(session) {
					return session, nil
				}
			}
			session.releasePrompt()
			err = errSessionRetired
		}
		if !errors.Is(err, errSessionRetired) {
			return nil, err
		}
		// Reacquisition runs asynchronously after Run returned. Use a private
		// snapshot so acquisition state updates cannot race with Runner reads.
		recoveryInvocation := &agent.Invocation{
			InvocationID:   invocation.InvocationID,
			Session:        invocation.Session.Clone(),
			SessionService: invocation.SessionService,
		}
		next, acquireErr := a.acquireSession(ctx, recoveryInvocation)
		if acquireErr != nil {
			return nil, errors.Join(errSessionRetired, acquireErr)
		}
		session = next
	}
	return nil, errSessionRetired
}

func (a *ACPAgent) promptBindingCurrent(session *acpSession) bool {
	if a == nil || session == nil || session.retired.Load() {
		return false
	}
	if a.sessions == nil || !a.sessions.isCurrent(session) {
		return false
	}
	if a.connections == nil || session.process == nil {
		return false
	}
	return a.connections.currentProcess() == session.process &&
		session.generation == session.process.generation
}

func (a *ACPAgent) cancelPromptAndWait(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	promptResults <-chan promptResult,
) error {
	select {
	case <-promptResults:
		return nil
	default:
	}

	cancelCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		defaultPromptCancelTimeout,
	)
	defer cancel()

	cancelWrite := make(chan error, 1)
	go func() {
		cancelWrite <- session.process.connection.Cancel(
			cancelCtx,
			acpsdk.CancelNotification{SessionId: session.id},
		)
	}()

	cancelWriteCh := (<-chan error)(cancelWrite)
	promptResultsCh := promptResults
	var cancelWriteErr error
	for cancelWriteCh != nil || promptResultsCh != nil {
		select {
		case cancelWriteErr = <-cancelWriteCh:
			cancelWriteCh = nil
		case <-promptResultsCh:
			promptResultsCh = nil
		case <-cancelCtx.Done():
			if promptResultsCh != nil {
				select {
				case <-promptResultsCh:
					promptResultsCh = nil
				default:
				}
			}
			if cancelWriteCh != nil {
				select {
				case cancelWriteErr = <-cancelWriteCh:
					cancelWriteCh = nil
				default:
				}
			}
			if cancelWriteCh == nil && promptResultsCh == nil {
				return nil
			}

			reason := fmt.Errorf("%w: %s", errPromptCancelUnconfirmed, cancelCtx.Err())
			switch {
			case cancelWriteCh != nil:
				err := errors.Join(reason, errors.New("session/cancel write did not finish"))
				return a.retireUnconfirmedPrompt(
					session,
					err,
				)
			case cancelWriteErr != nil:
				err := errors.Join(reason, cancelWriteErr)
				return a.retireUnconfirmedPrompt(
					session,
					err,
				)
			default:
				return a.quarantinePromptSession(
					ctx,
					invocation,
					session,
					reason,
				)
			}
		}
	}
	return nil
}

func (a *ACPAgent) quarantinePromptSession(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	reason error,
) error {
	call := metaCallFromInvocation(invocation)
	call.acpSessionID = string(session.id)
	closeErr, _ := a.closeACPSessionBounded(
		ctx,
		call,
		session.process,
		session.id,
	)
	if closeErr == nil {
		session.retire()
		a.sessions.remove(session.key, session)
		infoContext(
			ctx,
			"acpagent: closed ACP session after unconfirmed prompt cancellation; identity retained",
			append(acpSessionLogFields(session), "reason", reason)...,
		)
		// Closing releases the runtime Session, but does not establish whether
		// the original prompt or its tools produced side effects.
		return reason
	}
	a.retireSessionProcess(session.process, errors.Join(reason, closeErr))
	return errors.Join(reason, closeErr)
}

func (a *ACPAgent) retireUnconfirmedPrompt(
	session *acpSession,
	reason error,
) error {
	a.retireSessionProcess(session.process, reason)
	return reason
}

func promptRPCContext(
	ctx context.Context,
	process *processConnection,
) (context.Context, context.CancelFunc) {
	rpcCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if process == nil || process.ctx == nil {
		return rpcCtx, cancel
	}
	stop := context.AfterFunc(process.ctx, cancel)
	return rpcCtx, func() {
		stop()
		cancel()
	}
}

func promptContextError(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

func (a *ACPAgent) emitEvent(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	out chan<- *event.Event,
	evt *event.Event,
) error {
	if evt == nil {
		return nil
	}
	err := agent.EmitEvent(ctx, invocation, out, evt)
	if err != nil {
		fields := acpSessionLogFields(session)
		if invocation != nil {
			fields = append(fields, "invocation_id", invocation.InvocationID)
		}
		warnContext(ctx, "acpagent: emit event failed", append(fields, "error", err)...)
	}
	return err
}

func (a *ACPAgent) emitTerminalError(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	out chan<- *event.Event,
	err error,
) {
	if ctx == nil {
		ctx = context.Background()
	}
	a.logPromptTerminal(ctx, invocation, session, err)
	evt := a.promptTerminalErrorEvent(invocation, err)
	terminalCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx),
		defaultTerminalEventTimeout,
	)
	defer cancel()
	_ = a.emitEvent(terminalCtx, invocation, session, out, evt)
}

func (a *ACPAgent) logPromptTerminal(
	ctx context.Context,
	invocation *agent.Invocation,
	session *acpSession,
	err error,
) {
	if err == nil {
		err = errors.New("acpagent: prompt failed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	fields := acpSessionLogFields(session)
	if invocation != nil {
		fields = append(fields, "invocation_id", invocation.InvocationID)
	}
	fields = append(fields, "error", err)
	switch {
	case errors.Is(err, context.Canceled),
		errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, errSessionUpdateOverflow):
		warnContext(ctx, "acpagent: prompt stopped", fields...)
	default:
		errorContext(ctx, "acpagent: prompt failed", fields...)
	}
}

func (a *ACPAgent) promptTerminalErrorEvent(
	invocation *agent.Invocation,
	err error,
) *event.Event {
	if err == nil {
		err = errors.New("acpagent: prompt failed")
	}
	evt := event.NewErrorEvent(
		invocation.InvocationID,
		a.config.Name,
		model.ErrorTypeRunError,
		err.Error(),
	)
	responseErr := model.ResponseErrorFromError(err, model.ErrorTypeRunError)
	// Keep ACP's recovery classification even when the shared converter
	// preserves a lower-level ResponseError's code.
	var sessionErr *sessionError
	if errors.As(err, &sessionErr) {
		code := sessionErr.ErrorCode()
		responseErr.Code = &code
	}
	evt.Response.Error.Code = responseErr.Code
	return evt
}
