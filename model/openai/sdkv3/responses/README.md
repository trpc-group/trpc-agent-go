# OpenAI Responses adapter

Use `responses.New` when an application needs the OpenAI Responses API through
`model.Model`. This adapter is published from the standalone
`trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3` Go module for the
OpenAI Go SDK v3 generation. The `sdkv3` path identifies the SDK generation; the
adapter module has its own release version. The existing `model/openai`
package and `openai.New` remain available for Chat Completions. See
[module versioning and release](../README.md#module-versioning-and-release) for details.

This adapter is opt-in: the root framework keeps its Go 1.21 requirement and
existing Chat Completions defaults.

The module requires Go 1.25. Downstream modules that import it must use that
Go version or newer. When `WithAPIKey` and `WithBaseURL` are omitted, the
OpenAI SDK reads `OPENAI_API_KEY` and `OPENAI_BASE_URL`. Each request sends
the full client-managed conversation and uses `store=false` by default.
Ordinary `LLMAgent` and `Runner` use does not require reading or editing
`Message.ProviderData`.

```go
import (
    "trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
    "trpc.group/trpc-go/trpc-agent-go/model"
    "trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
    "trpc.group/trpc-go/trpc-agent-go/runner"
)

llm := responses.New("gpt-5")
assistant := llmagent.New(
    "responses-assistant",
    llmagent.WithModel(llm),
    llmagent.WithGenerationConfig(model.GenerationConfig{Stream: true}),
)
// Runner uses an in-memory session until Close when none is configured.
r := runner.NewRunner("responses-app", assistant)
```

`WithAPIKey` and `WithBaseURL` still set an explicit key or endpoint. Those
options, extra fields, and lifecycle rules are under
[Configuration and lifecycle](#configuration-and-lifecycle). For per-run headers, see
[Request headers and model wrappers](#request-headers-and-model-wrappers).

Runnable programs and the user-level walkthrough:

- [examples/openairesponses](../../../../examples/openairesponses)
- [Model guide (English)](../../../../docs/mkdocs/en/model.md#openai-responses-api)
- [模型指南（中文）](../../../../docs/mkdocs/zh/model.md#openai-responses-api)

The sections below are the detailed support, history, compatibility, and
recovery contract.

## Supported contract

- Full client-managed history on every request; `store=false` by default.
- System, user, and non-native assistant messages use `type: "message"` and
  an ordered `content` array, even for plain text. Text-only assistant messages use
  `output_text`; all other text, including text alongside an image or file, uses
  `input_text`. System messages stay in place; they are
  not promoted to `instructions` or relabeled as developer messages. Native
  Responses items are replayed separately, and text-only tool results remain strings.
- Text, reasoning summaries, refusals, and ordered local function calls.
- User text, images, files, [audio](#audio-input) and [video references](#video-input).
  JSON schema output and supported generation parameters. Tool declarations are sent as non-strict function schemas.
- Local function outputs with text, images and audio through explicit
  `RoleTool.ContentParts`. Text-only outputs keep their string format.
  A tool can return an authorized client video for the same model to inspect.
- Streaming text, refusal, and reasoning deltas are previews. The adapter
  collects output items, including unknown types, from
  `response.output_item.done` events in arrival order. A valid
  `response.completed` releases the result. Only then can Runner execute tools.
- A missing item does not block a completed call. If A has a done event and
  B has only an argument delta, only A runs, even when the terminal output
  lists both, is empty, or is omitted. Output indices can have gaps.
  The adapter skips done items when `type`, `id`, `call_id`, and `name`
  are all empty or absent. It also skips a streamed `function_call` if
  its `call_id` is missing, `null`, or a non-string value.
  Each retained item must pass validation.
  A blank or duplicate call ID still fails the whole turn.
  An unregistered tool gets a missing-tool result under its original
  `call_id`. A namespace that collides with a literal tool name is ambiguous.
- The adapter ignores the `output` field of `response.completed`, including
  `null` and unsupported items. Without done events, a successful stream
  can yield an empty answer and no calls even after visible text previews.
  Non-streaming requests still use the response output.
- A `response.completed` event with a nonblank string ID can omit the
  response status. An explicit status other than `completed` (including
  `null`), an error, or incomplete details prevent completion. An otherwise
  complete assistant message from a done event may omit its status. The
  adapter records that status as `completed` for native replay.
- API errors and incomplete/failed/cancelled responses produce error responses.
  Read failures and EOF before a terminal event are errors. Cancelling
  the request context closes the stream without committing partial calls.

The adapter handles `message`, `reasoning`, `function_call`,
[web search](#web-search), [tool search](#tool-search) and the four
[native video items](#completion-and-replay). It also
[retains unknown output items](#replaying-provider-records) for native replay.
Other hosted tool integrations, background execution, approval interactions,
`conversation`, `previous_response_id` and provider compaction are outside this
contract. Unsupported Chat-specific parameters fail validation.

## Audio input

Use `msg.AddAudioData(wavBytes, "wav")` or `msg.AddAudioFilePath(path)`
for a user recording. For a function result, return
`model.ToolResultContent` by value with an explicit audio part. If the tool
uses a formatter, see [tool result formatters](#tool-result-formatters).

```go
return model.ToolResultContent{
    {Type: model.ContentTypeAudio, Audio: &model.Audio{Data: mp3Bytes, Format: "mp3"}},
}, nil
```

Both routes send `input_audio.audio_url` as an inline base64 data URL.
Function audio stays in `function_call_output.output` with its original
`call_id`. The adapter accepts WAV and MP3 bytes or a complete audio data
URL in `Audio.URL`. A non-empty URL takes precedence. Remote URLs, raw PCM
and uploaded audio IDs are outside this adapter's audio contract. Each URL
is limited to 50 MiB including the prefix. Check clip duration, decoded audio
size and model access against the
[provider's audio limits](https://developers.openai.com/api/docs/guides/audio-understanding).

## Video input

Use one execution mode across the current message and retained history.
Even an unread video reference limits [model switching](#switching-models).
Use the [media example](../../../../examples/openairesponses#audio-and-video)
to try both paths.

| Source | User message | Who reads the video | Can call local functions |
| --- | --- | --- | --- |
| Application asset | `msg.AddVideoAssetID("render-v1")` | Your `video.Reader` | Yes |
| Files API upload | `msg.AddVideoFileID("file-abc123")` | The provider | No, hosted reads cannot share a request with tools requiring a client handoff |

A keyed `model.Video` in `Message.ContentParts` works the same way. Provide
exactly one of `AssetID` or `FileID`, without `URL` or `Data`. The adapter
does not fetch or upload videos. For hosted reads, upload the file with
`purpose=user_data` first and manage its lifetime. A compatible endpoint and
organization must enable the [video tool](https://developers.openai.com/api/docs/guides/tools-video-understanding).
The adapter has no model allowlist.

Use a separate session for hosted analysis. Removing the current function
declarations may leave client functions loaded by a retained Tool Search
output. The service can reject those definitions with hosted video even
when the earlier function call and result themselves are replayable. Use
client video for an agent that generates, inspects and revises clips.

Send at most one `input_video_reference` per `AssetID` or `FileID` in each
request, including retained history. If a user selects the same clip again,
name the selection in the follow-up and reuse the existing reference. If
the earlier reference has left the context, attach it again. Applications
can inspect `BeforeModelArgs.Request.Messages` in a `BeforeModel` callback
to make this decision on the current request. The adapter preserves user
attachments as supplied. Use a new ID for a new cut.

### Application-managed video

```go
// reader implements video.Reader in model/openai/sdkv3/responses/video.
llm := responses.New("gpt-6.3-astra", responses.WithClientVideoRead(reader))
msg := model.NewUserMessage("Find the first scene change.")
msg.AddVideoAssetID("render-v1")
```

Register the model with `LLMAgent` and pass `msg` to `Runner.Run` as usual.
With a non-nil reader, the adapter declares `video_read` in client mode
from the first model request, even on a text-only turn.
This keeps the tool list stable when a later message introduces an asset.
A `FileID` selects server mode instead. Without a reader or a video
reference, the adapter omits the video tool.

Client reads require a matching `AssetID` in a structured video part of
a user message or tool result in the request. An ID in text grants no access.
The model can request metadata, a time range, frames, audio, or both.
Implement [two methods](video/reader.go) on the application's reader.

```go
Metadata(ctx context.Context, assetID string) (video.Metadata, error)
Read(ctx context.Context, assetID string, req video.ReadRequest) (video.Segment, error)
```

Use an immutable asset ID of 1–64 UTF-8 bytes. The provider receives
the ID and the requested samples. Authorize each access, honor the context
and bound decoding work. The model can request a read before metadata.
Return JPEG or PNG frames in strictly increasing source time in
`[Start, End)`. Crop in source pixels before resizing. For audio, return
one WAV or M4A clip of at least 12.5 ms starting at `Start`. Omit audio
when returning frames from a silent source. Use `Segment.Diagnostic` alone
for a brief, safe explanation of an unavailable interval. Return an error
to stop the round on access or service failures. Avoid secrets in errors
because the framework can log them.

### A video returned by a function

An ordinary function can introduce a new asset to the main model by returning
a typed part. For asynchronous jobs, do this only once the result is authorized
and readable. The adapter associates each video with its function call,
so the status text can omit the asset ID.

```go
status := `{"status":"ready"}`
return model.ToolResultContent{
    {Type: model.ContentTypeText, Text: &status},
    {Type: model.ContentTypeVideo, Video: &model.Video{AssetID: "render-v1"}},
}, nil
```

For a video-only result the function output is the string
`{"video_ids":["render-v1"]}`. If the tool also returns text, images or
audio, the adapter appends that JSON as a separate `input_text` item
after the original content in the same `function_call_output`.

`function_call_output` cannot contain `input_video_reference`. The adapter
sends the results in call order, then one media-only `user` item for new
references in that batch. The session keeps the original tool message
and `call_id`. No tool text becomes a user instruction.
Plain IDs in text or JSON never attach media. Reusing a retained version
in another tool result does not attach it again. Returning a hosted
`FileID` from a function is unsupported.

### Tool result formatters

In `LLMAgent`, `function.WithResultFormatter` takes precedence over
`model.ToolResultContent`. The default tool message contains only the
formatted text, so the model receives no audio or video reference.

Omit the formatter to send the media parts automatically. To keep the
formatter, use a `ToolResultMessages` callback. Read the original parts from
`in.Result` and return a `model.RoleTool` message with those `ContentParts`
and `ToolID` set to `in.ToolCallID`. The callback replaces the default
message, so include any formatted text you want to keep as a text part.

### Completion and replay

The native items are `video_metadata_call`, `video_read_call`,
`video_metadata_call_output` and `video_read_call_output`. The provider handles
hosted reads within one response. Client calls leave `Done=false` until answered.
`LLMAgent` uses `ProviderActionCompleter` to obtain results, persist them
with `ToolName=responses.VideoReadToolName`, and continue. Direct callers
of `GenerateContent` own that loop. Each call makes one model request.
Client mode requires `store=false`. Keep the original reference, encrypted
reasoning, call order, matching results and `compression` in history.
The same wrapper and Graph constraints as [client search](#tool-search-boundaries)
apply. A saved result is replayed without invoking the reader again.

If an `AfterModel` callback replaces a final text answer in
`Message.ProviderData.Payload` with a client `video_metadata_call` or
`video_read_call`, also set `args.Response.Done = false` in that callback.
Editing the payload preserves `Done`. With `Done=true`, LLMAgent skips the reader.

If the reader returns an error, the run stops. To retry the pending calls,
resume the session with `model.Message{}` and `agent.WithResume(true)` before
sending a new user message. Reads in a batch can repeat. If A succeeds and B
fails before the batch returns, neither result has been saved. Check access
on every attempt.

Resume checks pending calls against session history before `BeforeModel` runs
again. The selected history or session summary must contain the structured
`AssetID`. A reference added only in `BeforeModel` is missing on retry.

A new top-level user turn with Runner, LLMAgent and the same Responses model
supersedes the pending turn, even when the new input includes `WithResume(true)`.
The outgoing history omits unanswered client `video_metadata_call` and
`video_read_call` items, including calls left with `Done=true` by a callback.
The original events stay in the session. The model can request new reads
of retained references. A client tool search still
requires a matching result, even in the same response as a video call.
Direct callers of `GenerateContent` manage interrupted history themselves.

A hosted read can omit its result or return timestamps without media.
The assistant's answer and the full response output remain in the session.
On the next request the adapter omits only the affected `video_read_call`
and its matching result if the interval, sampling parameters or media needed
for replay are missing. It keeps the file reference, complete reads and
diagnostic strings. The model can request another read of the file.

Budget for each client round trip. For example, requesting metadata,
requesting a segment and answering from that segment take three model
calls when performed separately. Generating or revising the clip can
require more calls. The [finalization request](#call-limit-finalization)
keeps `video_read`, the video references and any results already obtained.
It cannot request another read. A clip returned just before finalization
may still be unread.

During recovery, `ProjectProviderDataWithRequest` can identify interrupted
functions before the full history is available. The adapter checks video
references when reconciling `AfterModel` edits against the original request,
replaying history and dispatching client reads.

Frames and soundtrack bytes persist in `ProviderData`. Recheck tenant,
user and asset access before loading or replaying sessions. Apply retention
and size limits to the whole history, including old media. Each frame may
be up to 50 MiB before encoding. In a video request, all inline image and
audio data URLs together must be **under 512 MiB**, including the URL
prefixes. The adapter counts user inputs, function results and replayed
reads before sending the request. Remote URLs and omitted reads do not
count. Reduce the media or shorten history if the check fails. The adapter
does not drop frames to fit the limit. The provider also limits decoded audio.

### Video references across turns

- With `llmagent.WithAddSessionSummary(true)` and a selected
  [session summary](../../../../docs/mkdocs/en/session/summary.md#video-references),
  LLMAgent skips videos already attached by the user and groups the
  remaining selectors into one reference-only user message. It follows the
  default system summary and precedes retained history. It creates no
  session event. Retry with empty input uses the same selection.
- If the model reads `v1` from a summary and then `get_result` returns
  `v1` again, the original reference stays before the read. The function
  output still lists `v1` in `video_ids`. Only one `input_video_reference`
  is sent for that asset.
- If you queue a follow-up with `runner.EnqueueUserMessage` during that
  same run, refer to `v1` by name in text. Reattaching it as a user
  attachment suppresses the summary reference and leaves the earlier read
  without a preceding source. Request construction can then fail. To keep
  the attachment in the session, use `BeforeModel` to place the single
  reference before the first read and name `v1` in the follow-up text.
  Before removing or reordering attachments, use `slices.Clone` to copy
  `args.Request.Messages` and each affected message's `ContentParts`.
  Copying the messages alone can leave the parts shared with the session.
- Ordinary size-based tool-result compaction keeps the client `AssetID`
  with the recovery placeholder. Explicit `ForceCleanToolNames` removes
  the whole result when the policy applies. It cannot revoke a reference
  already saved in a summary or provided separately by a user.
- Without a usable summary, only retained structured sources are available.
  `WithMaxHistoryRuns` limits messages when summary injection is off.
  Video references never extend this window. If the source drops out
  during an active read or retry, the request fails. Allow room for the
  reference, calls, results and follow-up messages.
- A **new user turn** omits earlier reads and their outputs if the
  preceding reference is gone. This preserves text answers and unrelated
  tool records, including those in the same hosted response. A late
  reattachment allows a fresh read. It cannot supply a missing source
  retroactively. For example, a saved answer can still provide a caption,
  but checking a new detail requires the clip again.

### Invalid function arguments

A completed native `function_call` must have a name, a call ID and a string
`arguments` field. If that string does not contain a JSON object, the adapter
still returns the complete response, including its text and sibling calls.

LLMAgent and the graph tools node validate arguments only for calls admitted
for local execution. If validation fails, they skip the tool and its callbacks
and return a tool result under the original call ID explaining why the tool
did not run. Other calls can proceed, and the model can send a corrected call
in a later step.

If an LLMAgent execution filter (`agent.WithToolExecutionFilter`) defers a
call, the caller supplies the result. The graph tools node rejects unregistered
tools before checking their arguments. Neither path produces a tool result
for invalid arguments.
Direct model consumers must validate arguments before execution.

Native Responses history replays the **original string** with its tool result.
It is not replaced with `{}` or heuristically repaired. A compatible endpoint
may still reject that history. Conversion to Chat Completions or Gemini
remains strict and reports the offending call instead of inventing arguments.
Manually imported non-native history keeps its existing validation.

## Web search

Use `responses.WithHostedTools(responses.WebSearch{})` to let a supporting
provider search the web. The zero value declares only `{"type":"web_search"}`.
The provider executes the search. It requires no local tool registration,
callback, or `function_call_output`. [Tool search](#tool-search) discovers
local tools and can be enabled independently on the same model.

```go
llm := responses.New("gpt-5.4",
    responses.WithHostedTools(responses.WebSearch{
        Filters: &responses.WebSearchFilters{AllowedDomains: []string{"go.dev"}},
        SearchContextSize: "low",
    }),
)
```

- `Filters` accepts `AllowedDomains` and `BlockedDomains`. Omit the URL scheme.
  `UserLocation` supplies an approximate location. Leave `ExternalWebAccess`
  nil for the provider default, or pass a pointer to false for cache-only search.
- `WebSearch.ExtraFields` supplies additional JSON keys on the tool itself.
  `WithExtraFields` sets request fields. For example, use
  `"tool_choice": map[string]any{"type": "web_search"}` in request extra fields
  to require a web search for that request. A model-level choice applies to
  each ordinary step. The provider validates values such as `SearchContextSize`.
- A cache-safe summary fork keeps the parent's tool declarations for prefix
  caching and sets `tool_choice` to `"none"` to override forced searches.
  Standalone summaries, retries after context overflow and forks that drop
  tools to fit the input budget omit optional declarations, including web
  search. A video reference still needs its matching `video_read` declaration.
  Any remaining tools, including those in history, are disabled with
  `tool_choice: "none"`.
- Disabling calls still leaves the retained declarations in the model input.
  The summarizer estimates request tools before the adapter adds hosted tools.
  Their token cost varies by model and endpoint. If needed, lower
  `summary.WithRequestInputTokenBudget` to leave room for that cost.
- The provider may use search queries derived from the conversation. Local
  function permissions and callbacks do not intercept hosted searches.
  Select a model without web search for runs that must not offer it.

Streaming and non-streaming completions retain the ordered `web_search_call`
items and `url_citation` annotations in `Message.ProviderData.Payload`.
The adapter preserves the provider's search status, including `searching`
or `in_progress` in a completed response. It replays the search items and
citations with the original reasoning and answer even when a later
request no longer offers web search. Use a root framework version whose
Responses history reader recognizes `web_search_call` before deploying the adapter.

The [chat example](../../../../examples/openairesponses/chat/main.go) decodes
the payload as the SDK's output item array. Display citations as prominent,
clickable links in the corresponding text. Their offsets refer to the original
text, so avoid applying them to a rewritten answer. To also request the sources
consulted during a search, set
`responses.WithExtraFields(map[string]any{"include": []string{"web_search_call.action.sources"}})`.
These sources can include pages the answer did not cite.
See the [OpenAI web search guide](https://developers.openai.com/api/docs/guides/tools-web-search).

## Choosing a subset of tools

If an agent has both `lookup_invoice` and `submit_expense`, a read-only step
can limit the model to `lookup_invoice` while sending both definitions.
Keeping the definitions stable can help with
[prompt caching](https://developers.openai.com/api/docs/guides/prompt-caching).

```go
choice := map[string]any{
    "type": "allowed_tools",
    "mode": "auto",
    "tools": []map[string]any{
        {"type": "function", "name": "lookup_invoice"},
    },
}
events, err := r.Run(ctx, userID, sessionID, message,
    agent.WithModelRequestExtraFields(map[string]any{"tool_choice": choice}),
)
```

`responses.WithExtraFields` sets a model default. The run option above uses
the `trpc.group/trpc-go/trpc-agent-go/agent` package and applies to each model
call in the run. To change one call, replace the entire `tool_choice` value
in a `BeforeModel` callback. Editing a nested map can affect other calls.

For example, register these callbacks with `llmagent.WithModelCallbacks(callbacks)`.
The application supplies `readyToAnswer` to decide when to stop calling tools.

```go
callbacks := model.NewCallbacks().RegisterBeforeModel(
    func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
        if readyToAnswer(ctx) {
            if args.Request.ExtraFields == nil {
                args.Request.ExtraFields = make(map[string]any)
            }
            args.Request.ExtraFields["tool_choice"] = "none"
        }
        return nil, nil
    },
)
```

- `"auto"` inside `allowed_tools` lets the model answer directly or call a
  listed tool. `"required"` requires at least one call from the list on
  **each** request that carries it. Set `"tool_choice": "none"` to turn off
  tool use for one request while retaining the declarations.
- Supply a nonempty `[]map[string]any` or JSON-decoded `[]any` of objects.
  Each reference needs a nonempty `type`, and functions need a nonempty
  `name`. The adapter preserves other reference fields. The endpoint decides
  which references are callable. A reference does not register a tool, add
  hosted-tool support, hide definitions, or check execution permissions.
  Use a tool permission policy to enforce local authorization.
- An exact request `tool_choice` replaces the model choice, including legacy
  dotted paths. Dotted paths alone still work. Changing `tool_choice.type`
  starts a new choice without fields from the previous type. Combining the
  exact key and subpaths at the same level fails before HTTP. Model defaults
  must be valid even when a request overrides them.

### Call-limit finalization

Enable finalization on the agent with `llmagent.WithLLMCallLimitFinalization`
or `llmagent.WithToolIterationLimitFinalization` and a positive matching
limit. Setting a limit alone keeps the existing hard stop. The final call
counts toward `WithMaxLLMCalls`.

Responses retains the tools selected for the final request, including
functions, tool search, video reads and web search. `BeforeModel` callbacks
still see the request tools. The adapter overrides forced choices with
`tool_choice: "none"` and rejects new local calls. No additional model option
is needed. A model wrapper must forward `PreservesToolsWhenDisabled() bool`
to keep request tools visible to the flow.

If only replayed items such as `additional_tools`, `tool_search_output` or
`configuration_update` supply tools, the adapter still sends `"none"`.
If neither the request nor its history declares tools, it omits `tool_choice`.

## Tool search

[Tool search](https://developers.openai.com/api/docs/guides/tools-tool-search)
lets the model load tool definitions when it needs them instead of receiving
every definition up front. It is opt-in and requires a model that supports
`tool_search`; the OpenAI guide lists `gpt-5.4` and later.

- `WithHostedToolSearch()` declares deferred tools with `defer_loading: true`
  and adds `{"type":"tool_search"}`. The API searches and loads tools inside
  the same response, which stays `Done`.
- `WithClientToolSearch(handler)` leaves deferred tools out of the request and
  adds a client `tool_search` tool whose arguments have a `query` string. When
  the model searches, `handler` returns tool entries to load and execute. It
  can select deferred candidates, replace their tool objects, or return tools
  from an external catalog. The adapter records a `tool_search_output` with
  their definitions. Search is available even when no deferred tools are
  registered. A nil handler makes `GenerateContent` fail.

The two options are mutually exclusive; the later one wins. Wrap a tool or
ToolSet with `tool/deferred` to select what is deferred, then register it with
the agent as usual. Other tools keep their own `tool.DeferredTool` preference.
Deferred tools stay registered, filtered, and executed by the agent; only the
request changes. In hosted mode, requests without deferred tools and without
tool search history are unchanged. Adapters without tool search, such as Chat
Completions, ignore deferral.

Tools registered and allowed for the request remain executable even before a
search loads their definitions. Use the existing tool filters and permission
callbacks to enforce access restrictions; deferral controls schema exposure.

```go
import "trpc.group/trpc-go/trpc-agent-go/tool/deferred"

llm := responses.New("gpt-5.4", responses.WithHostedToolSearch())
agent := llmagent.New(
    "support",
    llmagent.WithModel(llm),
    llmagent.WithTools([]tool.Tool{currentTime, deferred.Tool(shippingETA)}),
    llmagent.WithToolSets([]tool.ToolSet{
        // Defer one CRM member; the others stay visible up front.
        deferred.ToolSet(crm, deferred.WithFilter(tool.NewIncludeToolNamesFilter("list_orders"))),
        // Defer the whole billing ToolSet.
        deferred.ToolSet(billing),
    }),
)
```

With no options, every wrapped tool is deferred. `deferred.WithFilter` selects
which tools to defer. The filter receives the original tool at request time;
for ToolSets, that is the original member before the framework adds a name
prefix. It returns true to
defer the tool and false to keep it eager, overriding the wrapped tool's own
`tool.DeferredTool` preference in either case. `deferred.WithFilter(nil)` restores
the default of deferring every wrapped tool. If set more than once, the last
filter wins. The same ToolSet wrapper can be registered with
`WithActivatableToolSets`, and it applies the filter to members refreshed from
the original ToolSet, including MCP members. Wrapping does not open a new
connection; closing the wrapped ToolSet closes the original. A nil original
returns nil.

Agent and run tool filters receive the registered wrapper. `Declaration()`
and `tool.MetadataOf` remain available; a filter that needs the original
concrete type can follow the existing `Original() tool.Tool` convention,
unwrapping more than once if needed.

### Namespaces

A ToolSet with at least one deferred member is sent as a `namespace` named
after the ToolSet. Members keep their original names inside it, and eager
members are sent without `defer_loading`. The namespace description comes from
`tool.ToolSetDescriber`; an MCP ToolSet returns `ConnectionConfig.Description`.
Without one, the description is `Tools from the <name> tool set.` ToolSets
without deferred members, and standalone tools, keep their ordinary top-level
function names.

For a custom ToolSet, keep the description in the instance and implement the
optional `Description()` method. The following application-defined type can
be used for the `billing` value registered above; `lookupInvoice` and
`listInvoices` are existing `tool.Tool` values:

```go
import (
    "context"

    "trpc.group/trpc-go/trpc-agent-go/tool"
)

type staticToolSet struct {
    name        string
    description string
    tools       []tool.Tool
}

func (s staticToolSet) Tools(context.Context) []tool.Tool { return s.tools }
func (s staticToolSet) Close() error                     { return nil }
func (s staticToolSet) Name() string                     { return s.name }
func (s staticToolSet) Description() string              { return s.description }

// In the agent setup, before registering the ToolSet:
billing := staticToolSet{
    name:        "billing",
    description: "Look up invoices, payments, and refunds.",
    tools:       []tool.Tool{lookupInvoice, listInvoices},
}
```

The deferred wrapper forwards `Description()`, and the adapter uses its value
as `namespace.description` and `ToolSearchEntry.NamespaceDescription`.

A function call returned with a namespace is mapped back to the tool that the
agent registered for that member, for example `crm_lookup` for `lookup` in
`crm`. The mapping uses the stored namespace and member name, without parsing
the registered name. Registered names must remain unique across ToolSets and
standalone tools; namespace grouping does not resolve collisions in the
agent's name-keyed tool registry. The native item keeps its namespace for the
next request. An unknown namespaced call becomes a not-found tool call named
`<namespace>.<name>` and
never falls back to a tool with the bare name. A namespace name that equals a
top-level function name fails the request. After an `AfterModel` payload edit,
the flow uses `ProjectProviderDataWithRequest` to resolve namespaced calls
against the request's tool bindings, including original-name ToolSets. An edit
to function arguments preserves the executor selected for that call ID,
namespace, and function name. See [Editing native output](#editing-native-output)
for argument validation after callbacks. If a callback introduces a call such as
`weather.weather` that could select two executors, reprojection reports
ambiguity before execution. To explicitly select a top-level function, use
its name with an empty namespace. Direct
`ProjectProviderData` calls have no request, so they reject namespaced calls.

### Client-executed search

The built-in keyword handler searches the current request's deferred candidates
by model-facing name, namespace, and tool description. For example, `records`
matches both `customer_records` and `customerRecords`. It shares lexical
scoring with `plugin/toolsearch`. An exact name match limits the results to
that name. Otherwise, the handler ranks positive-scoring matches and returns
up to five by default. Set a lower limit to load fewer tool definitions per
search. The following configuration loads at most three.

```go
import "trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/toolsearch"

search := toolsearch.NewKeyword(toolsearch.WithKeywordMaxResults(3))
llm := responses.New("gpt-5.4", responses.WithClientToolSearch(search))
```

The handler returns entries containing both the model-facing identity and the
tool object to execute:

```go
type ToolSearchHandler func(context.Context, *ToolSearchRequest) ([]ToolSearchEntry, error)

type ToolSearchEntry struct {
    Namespace            string
    NamespaceDescription string
    Name                 string
    Tool                 tool.Tool
}
```

The handler receives a `ToolSearchRequest`:

- `CallID` is the `tool_search_call` it answers.
- `Arguments` holds the raw arguments, and `Query` holds their `query` string.
- `Candidates` lists deferred tools available to load. A registered candidate
  becomes available again when its replacement binding expires.

Candidates come from the request tools, so agent and run tool filters apply
before they reach the handler. Read a candidate's declaration through
`entry.Tool.Declaration()`. The model calls the function by its `Namespace`
and `Name`. For a ToolSet member such as `billing.lookup_invoice`, `Name`
is `lookup_invoice` even if the registered tool is named `billing_lookup_invoice`.
A new entry can omit `Name` to use the tool's declaration name. An empty
`Namespace` declares a top-level function.

Responses skips nil tools and tools without declarations in the model request.
Each entry returned by the handler must contain a tool with a declaration.
Return an empty list when the search finds no tools.

This handler returns matching invoice candidates or loads an external tool
when the local catalog has no match.

```go
import (
    "context"
    "strings"

    "trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
    "trpc.group/trpc-go/trpc-agent-go/tool"
)

func invoiceSearch(catalogTool tool.Tool) responses.ToolSearchHandler {
    return func(_ context.Context, req *responses.ToolSearchRequest) ([]responses.ToolSearchEntry, error) {
        if !strings.Contains(strings.ToLower(req.Query), "invoice") {
            return nil, nil
        }
        var entries []responses.ToolSearchEntry
        for _, entry := range req.Candidates {
            if strings.Contains(strings.ToLower(entry.Tool.Declaration().Description), "invoice") {
                entries = append(entries, entry)
            }
        }
        if len(entries) == 0 {
            entries = append(entries, responses.ToolSearchEntry{
                Namespace:            "external_billing",
                NamespaceDescription: "Invoice lookup tools.",
                Tool:                 catalogTool,
            })
        }
        return entries, nil
    }
}

// catalogTool is an application-owned tool.Tool with an invoice declaration.
llm := responses.New("gpt-5.4", responses.WithClientToolSearch(invoiceSearch(catalogTool)))
```

To substitute a sandbox implementation, copy a candidate and set
`entry.Tool = sandboxTool` before returning it. The model calls the same
namespace and function name with the sandbox tool's schema. The sandbox tool
receives those arguments through the usual permissions and tool callbacks.
`Run.ToolFilter` also applies to replacements and external tools. Each returned
entry needs a tool with a declaration and a distinct model-facing identity.
If two entries in one result map to the same execution key, the search
fails before either entry can be used. A nil or empty slice reports a search
with no matches.

The agent borrows returned objects for this Run. The application owns their
resources. Session history keeps the schema seen by the model. In a later Run,
an original candidate can execute through the agent's registered tool when
its namespace and function name still match, even if the ToolSet's naming
mode has changed. A call to a replacement or external tool from an earlier Run returns a tool error
asking the model to search again. If that tool is now registered as deferred
under the same namespace and name, the handler can select it from
`Candidates`. Later searches use this latest selection.

Client search passes the candidate list to the handler. The Responses API
receives deferred tool definitions through the search output, which appends
them to the input history. With its default prompt and a fixed tool
configuration, LLMAgent includes its tool guidance from the first request,
even with an entirely external catalog.

When using `GenerateContent` directly, check `IsFinalResponse()` for completion.
A pending client search has `Done == false`. Its choice has a nil `FinishReason`
unless it also contains ordinary function calls, which use `"tool_calls"`.
LLMAgent completes the search through `model.ProviderActionCompleter` before
running those functions. `CompleteProviderActions` runs the configured handler
and returns one tool message per search:

- `ToolID` is the call ID and `ToolName` is `ToolSearchToolName`.
- `Content` is a display summary such as `{"loaded_tools":["billing_lookup"]}`.
- `ProviderData` holds the complete `tool_search_output`, including the
  loaded definitions.

The flow publishes and persists that message, and model callbacks see the
search response, before the next model step. Tool callbacks do not run for a
search because it is not a tool call.

If the selected sequence contains a client search, the configured handler
runs even if the terminal did not repeat the search. Disabling tools prevents
the search from running and returns an error. Otherwise, if client search is
not configured, a streaming response that also calls a registered ordinary
function gets an empty `tool_search_output` for the search's `call_id`.
No handler runs, and the ordinary calls still use the usual tool
executor. Search-only and non-streaming responses still fail if they request
an unconfigured client search.

Loaded definitions stay in history, and the top-level tools of later requests
remain the eager tools plus `tool_search`. A loaded tool stays loaded while
its `tool_search_output` remains in the request history. A history limit or
summary that drops the output unloads the tool, and it becomes a candidate
again.

If the handler fails, LLMAgent emits an error and ends the run. Both the
unanswered search and any ordinary function calls in that response stay
pending. Before sending another user message, resume the same session with
`model.Message{}` and `agent.WithResume(true)`. Once the search succeeds,
LLMAgent executes the pending functions and sends their results and the
search output in the next model request.

If some search results were persisted before an interruption, resume reuses
their loaded definitions and retries only the unanswered searches.

To let the model continue without the tools, return an empty result instead
of an error. Canceling the run context stops the search without an output or a
search error. The handler may be called concurrently for different requests.

When switching from client search to hosted search on a different configured model, a hosted result that explicitly
lists the same function (namespace and name) supersedes its earlier client
selection. Later calls in that response and subsequent turns use the current
registered tool. An empty result or a result for another function preserves
the previous binding.

#### Semantic search handler

To search the current run's candidates by meaning, pass an
`embedder.Embedder` to `toolsearch.NewSemantic`:

```go
import (
    openaiembedder "trpc.group/trpc-go/trpc-agent-go/knowledge/embedder/openai"
    "trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses"
    "trpc.group/trpc-go/trpc-agent-go/model/openai/sdkv3/responses/toolsearch"
)

// In a function returning an error:
search, err := toolsearch.NewSemantic(openaiembedder.New(),
    toolsearch.WithSemanticMaxResults(3),
)
if err != nil {
    return err
}
llm := responses.New(modelName, responses.WithClientToolSearch(search))
```

The handler ranks the candidates by cosine similarity and keeps their order
on ties. The default result limit is 5 and the default minimum score is
0.4. Use `WithSemanticMaxResults` and `WithSemanticMinScore` to tune those
values for your embedder and tool catalog. It returns entries from the
current request so each match keeps its current execution binding.

Each search with a nonblank query and usable candidates embeds the query and
any uncached candidate text. A remote embedder receives the query and tool
metadata, including model-visible names,
namespaces, descriptions, and top-level parameter details. Cold searches can
add latency and embedding charges. Concurrent searches can repeat a cache
miss. Reuse the handler across runs to retain its bounded in-memory cache of
candidate vectors. Create a new handler to clear the cache or change embedders.

An empty result loads no tools. Embedding failures follow the client search
error and resume path described above. Supply your own `ToolSearchHandler`
to use an external catalog or a different ranking strategy.

#### Decision-backed client search

Use `responses/toolsearch.NewDecision` to rank the request's registered
candidates with a `decision.Decider`. Before filtering, the handler passes the
query and each evaluated candidate's name, description, namespace, and
namespace description to the decider. A remote decider receives this metadata
even for candidates that are never loaded. The decision request omits tool
parameter schemas.

By default, the handler returns all answered candidates with probability ≥ 0.5,
in descending probability order. Ties keep their candidate order. For a
custom threshold and a limit of five matches per search:

```go
// decider implements decision.Decider.
handler, err := toolsearch.NewDecision(decider,
    toolsearch.WithDecisionMinProbability(0.6),
    toolsearch.WithDecisionMaxResults(5),
)
if err != nil {
    return err
}
llm := responses.New(modelName, responses.WithClientToolSearch(handler))
```

Setting the minimum to zero includes zero-probability answers, so pairing it
with a limit selects the highest-ranked candidates even when their scores are
low.

The handler sends one request with one predicate for each eligible candidate.
The candidate count must fit the selected Decider's question limit. For
example, the Gemini Decisions adapter accepts up to 1,000 questions per
request. `WithDecisionMaxResults` limits the returned matches after evaluation.

Any refused predicate, incomplete batch, or reported truncation returns an
error through the client search error and resume path, even if other candidates
matched.

### Tool search boundaries

- Client search needs a flow that completes provider actions. LLMAgent and
  Runner do. Graph LLM nodes report `model response requests provider
  actions, which graph LLM nodes do not complete`. Hosted search there applies
  to tools implementing `tool.DeferredTool`, including wrapped tools.
- Model wrappers that do not forward `model.ProviderActionCompleter`, including
  the current failover and hedge wrappers, cannot complete client searches.
  LLMAgent then stops with `model "..." does not complete provider actions`.
- Resume is not exactly-once. A crash after the handler returns and before its
  output is stored runs the handler again. Resume applies the session history
  policy to events preceding the pending response, then reuses results already
  saved for that response. Resume candidates exclude loaded tools with usable
  bindings. A deferred registration can be selected again
  when its previous binding expired.
- A response can contain both a client search and function calls. If only
  some ordinary function results were stored, resume does not run the
  remaining function calls, as described under
  [Tool recovery boundaries](#tool-recovery-boundaries).
- An `AfterModel` callback must keep `Done` false on a client search response.
  Marking it `Done` skips the search, and the next request fails because the
  call has no output.
- Partial ToolSet deferral in client mode sends the eager members in a
  top-level namespace and later loads deferred members into a namespace with
  the same name. Top-level tool definitions stay unchanged across the search
  and execution requests.
- A run-scoped profile that overrides tool declarations, as in prompt
  iteration, changes the model-facing declaration but preserves the tool's
  deferral decision.
- Do not combine native tool search with `plugin/toolsearch`. The plugin has
  its own deferred-tool registration and does not use `tool.DeferredTool`.

## Images returned by local tools

Use `ToolResultMessages` to return text and images in one `RoleTool` message.
Keep the `ToolID` from `DefaultToolMessage`. The adapter sends the parts as
`function_call_output.output`, associated with the original `call_id`.

```go
type imageResult struct {
    Data   []byte `json:"-"` // Raw bytes, omitted from default JSON text.
    Format string `json:"format"`
}

callbacks := tool.NewCallbacks().RegisterToolResultMessages(
    func(_ context.Context, in *tool.ToolResultMessagesInput) (any, error) {
        if in.ToolName != "read_image" {
            return nil, nil
        }
        result, ok := in.Result.(*imageResult)
        if !ok || result == nil {
            return nil, nil
        }
        msg, ok := in.DefaultToolMessage.(model.Message)
        if !ok {
            return nil, fmt.Errorf("unexpected default tool message type %T", in.DefaultToolMessage)
        }
        msg.Content = "Image returned by read_image."
        msg.AddImageData(result.Data, "auto", result.Format)
        return msg, nil
    },
)
// Set llmagent.WithToolCallbacks(callbacks) on the Responses agent.
```

This snippet uses `context`, `fmt`, and the framework's `model` and `tool`
packages. The [runnable ReadImage example](../../../../examples/openairesponses/imagetool)
resolves an image ID to a configured local file. Implement image-ID resolution,
authenticated downloads, and image size limits in the application as needed.

- With at least one image part, non-empty `Content` becomes the first
  `input_text` block, followed by `ContentParts` in order. Text-only results keep
  the existing string format, including concatenated text parts.
- `AddImageData` accepts raw bytes and a format such as `png` or `image/png`.
  The adapter base64-encodes the bytes once. Use `AddImageURL` for a URL or an
  already encoded `data:image/...;base64,...` URL. As for user images, a
  non-empty image URL takes precedence over data; absent format defaults to PNG.
- JSON arrays and base64 strings in `Content` remain ordinary text. Convert
  application-specific result formats explicitly in the callback. Generic
  files remain unsupported in function outputs. See [Audio input](#audio-input)
  and [Video input](#video-input) for their distinct mappings.
- Keep binary data out of default JSON text and use a concise `Content`
  description to avoid also sending the image as text. History retention and
  compaction policies still apply; retained image bytes are persisted as part
  of the message.
- The model and gateway must support images in Responses function outputs.

For a screenshot history, resize at the tool boundary when creating the image
part. `detail: "low"` is a provider hint, not a pixel resize. The
[ReadImage example](../../../../examples/openairesponses#readimage-tool)
shows how to keep only the newest N screenshots in the model request without
changing stored results or their call IDs. A moving window changes the prefix
from the first replaced image onward; earlier unchanged input can still be
eligible for prompt caching.

Standalone [session summaries](../../../../docs/mkdocs/en/session/summary.md)
use a text prompt. The default tool-result formatter reads `Message.Content`,
not image parts. Put any description the summarizer needs in that field.
With `summary.WithCacheSafeForking(true)`, a summary can instead reuse a
parent request containing images. Set `summary.WithModelCallbacks` on the
summarizer for a separate image policy, or use standalone summaries when
images must not be sent. Do not rewrite opaque `ProviderData`
to enforce an image window for ordinary local tool results.

## Unknown field, event, and item compatibility

These three cases have different contracts:

- Unknown JSON fields on supported native output items remain in the
  provider-owned native payload. They survive `Message` JSON persistence and
  are sent unchanged with that native item on the next request. Treat them as
  opaque provider state; this adapter does not interpret them.
- Keepalives and unknown SSE event extensions are ignored by model projection
  and cannot commit content, tool calls, or ProviderData. The adapter uses
  the JSON `type` in `data:`, not the SSE `event:` name. If decoding fails
  (even for plain text under `event: error`), it logs a debug diagnostic
  without the payload and skips the frame. A damaged frame can therefore
  lose text or a tool call. Other complete calls can still run. An empty
  success does not trigger failover.
  Decoded failures such as `error` and `response.failed` stop the stream,
  as do decoded events missing `type` and stream read errors. EOF before
  a terminal event is an error.
- Unrecognized top-level output items are preserved automatically. The
  adapter still validates message content, reasoning, function calls and
  tool search items. Unknown content parts inside a message still fail.

### Replaying provider records

If a provider returns a `vendor_lookup_call` followed by an answer, the
adapter keeps both items in order in `Message.ProviderData`. The next
Responses request includes both items in `input`. No option or local tool
registration is needed. Only the answer contributes to visible text.

This applies even if the SDK has no type for the record. The adapter preserves
its JSON without interpreting its status, arguments or execution fields.
A response containing only such items can finish with no visible text.

The adapter does not run local tools or grant approval based on an unknown
item. If a provider returns a `computer_call_output` with
`acknowledged_safety_checks`, the adapter replays the check IDs without
verifying who acknowledged them. The receiving endpoint may treat those
IDs as confirmation from your application.

Automatic replay assumes you trust both the provider that supplied the record
and the receiving endpoint. If your application handles approvals or other
client actions, you can inspect `Message.ProviderData.Payload` in an
[`AfterModel` callback](#native-history-and-ownership) before the framework
saves the response.

In a stream, each record needs its own `response.output_item.done` event.
If only the answer has a done event and `vendor_lookup_call` appears only in
the `output` of `response.completed`, the next request replays just the answer.
For gateways that send records only in the final response, use non-streaming
mode so the adapter reads the full `output` array.

The adapter also replays an `item_reference` such as
`{"type":"item_reference","id":"msg_saved"}` in its original position.
The adapter leaves resolution to the receiving endpoint.

Each retained item needs one lowercase `type` key with a nonblank string
value. Duplicate keys or case variants of that top-level field are rejected
so projection and replay agree on the item type. The adapter rejects
`function_call_output` and `mcp_approval_response` in model output because
the application supplies local function results and approval decisions.
If the next endpoint rejects a replayed record, its error is returned to the
caller. Other protocols keep their own conversion checks. Older readers may
reject newer history. Consider session retention and the receiving endpoint
when records contain sensitive data or large results.

## Native history and ownership

For streaming replay, the provider must send encrypted reasoning in
`response.output_item.done`. The adapter preserves each reasoning item
as received, even if IDs repeat. It never adds or replaces encrypted
content from the terminal `output`.

Each completed response stores the selected output items in order, including
opaque encrypted reasoning, annotations, item IDs, and message phase, in
`Message.ProviderData`. The adapter never synthesizes reasoning IDs, native items,
or tool calls from streamed deltas or a reasoning summary. It explicitly
requests encrypted reasoning so stateless continuation can retain provider
state. Additional include names are unioned with that required item and cannot
replace it.

`Message.ToolCalls` supplies the arguments for local tool execution. To override
them for an execution, return `tool.BeforeToolResult.ModifiedArguments` from a
`BeforeTool` callback. The next model request uses the native call from
`ProviderData` and pairs it with the tool result by call ID.

`Content` and `ReasoningContent` are editable display fields. The session also
persists `ProviderData`, which supplies the native items for the next model
request. Redacting display fields alone leaves the original text in native
history.

### Editing native output

The adapter sets `Protocol` to `openai.responses` and `Model` to the configured
model name. Keep both fields when editing native output. Decode `Payload` using
your SDK, edit the items, and assign the encoded JSON back to `Payload`.

The following `AfterModel` callback uses the official SDK to edit calculator
arguments. Unedited items keep their original JSON. Use
`ResponseOutputMessageParam` when editing a message so its ID, status, and phase
remain present. SDK serialization of an edited item may omit fields unknown to
that SDK version; it is not a general lossless JSON editor.

```go
import (
    "context"
    "encoding/json"

    sdkresponses "github.com/openai/openai-go/v3/responses"
    "trpc.group/trpc-go/trpc-agent-go/model"
)

func rewriteCalculator(_ context.Context, args *model.AfterModelArgs) (*model.AfterModelResult, error) {
    if args.Error != nil || args.Response == nil || args.Response.IsPartial ||
        len(args.Response.Choices) == 0 {
        return nil, nil
    }
    msg := &args.Response.Choices[0].Message
    if msg.ProviderData == nil {
        return nil, nil
    }
    var items []sdkresponses.ResponseOutputItemUnion
    if err := json.Unmarshal(msg.ProviderData.Payload, &items); err != nil {
        return nil, err
    }
    output := make([]json.RawMessage, len(items))
    for i, item := range items {
        output[i] = json.RawMessage(item.RawJSON())
        fn, ok := item.AsAny().(sdkresponses.ResponseFunctionToolCall)
        if !ok || fn.Name != "calculator" {
            continue
        }
        var call sdkresponses.ResponseFunctionToolCallParam
        if err := json.Unmarshal(output[i], &call); err != nil {
            return nil, err
        }
        call.Arguments = `{"a":9}`
        encoded, err := json.Marshal(call)
        if err != nil {
            return nil, err
        }
        output[i] = encoded
    }
    encoded, err := json.Marshal(output)
    if err != nil {
        return nil, err
    }
    msg.ProviderData.Payload = encoded
    return nil, nil
}

// Register on the Responses agent using llmagent.WithModelCallbacks(calculatorCallbacks()).
func calculatorCallbacks() *model.Callbacks {
    return model.NewCallbacks().RegisterAfterModel(rewriteCalculator)
}
```

After the completed `AfterModel` callback chain finishes, an edited native
record is projected again before the response is emitted, persisted, or used
for local tool execution. The new payload updates `Content`, `ContentParts`,
reasoning fields, `ToolCalls`, and the choice finish reason. If a callback edits
both the payload and its projections, the payload takes precedence.

- An `AfterModel` edit to `Message.ProviderData.Payload` that introduces
  malformed arguments in a new or changed call fails before persistence or
  execution. Unrelated edits may preserve a malformed string from the model.
- Editing only `Message.ToolCalls[i].Function.Arguments` changes local execution.
  If an admitted local call has [invalid arguments](#invalid-function-arguments),
  the executor skips it and returns a tool result explaining why.
  The next Responses request pairs that result with the original native
  arguments using the same call ID.

Ordinary Chat Completions responses retain their existing callback behavior.

The framework stores the record under `provider_data` with `provider`, `model`,
and `payload` keys. The configured model identifies the producer. Models implement the optional
`model.ProviderDataProjector` capability to project edited native records;
`model.ProviderDataRequestProjector` also receives the request to resolve
namespaced tool identities. Wrappers must forward these capabilities to support
such edits. Built-in failover and hedge wrappers do so. `BeforeModel` edits
affect only the current request's detached history, while `BeforeTool` edits
affect only the current tool execution.

Redis retains its existing skip-on-decode-error history policy, including
events with invalid ProviderData. Each history read logs at most one warning
when skipping malformed events. A successful read does not guarantee that no
malformed records were skipped.

History processing treats each native record as one output unit: empty
records, item order, reasoning, call order, and call IDs are preserved, native
assistant messages are not merged with their neighbors, and their reasoning is
not stripped. The ordinary history pipeline otherwise applies unchanged:
tool-result compaction, oversized-result truncation, result reordering,
summary cutoffs, and `MaxHistoryRuns` behave as they do for legacy history.

- A completed prefix, including completed native tool rounds, may be replaced
  by a normal session summary. The summary is new semantic context, not a
  lossless continuation of the removed prefix, and cannot recover opaque
  reasoning that has been removed.
- When a summary cutoff runs through a native tool round, the original record
  and every result that answers its calls are restored together. Legacy
  history keeps restoring only the calls whose results follow the cutoff.
- `MaxHistoryRuns` still counts messages. A pending native call followed solely
  by its tool results can extend the window to retain that round. When a new
  user turn follows an interrupted call that remains in the window, each missing
  result adds one request-only output after trimming. The outgoing history
  can therefore exceed the message limit. Completed native rounds are
  removed whole.
- `ToolTranscriptModeOmitPreviousCompleted` rebases completed tool rounds of
  earlier requests: their calls and results are removed, visible text remains
  as ordinary assistant history, and the native record and its reasoning are
  dropped. Rounds of the current request are never rebased.
- Native call arguments in a resumed tool round are not compacted; their tool
  results are.
- An incomplete per-call result round is kept intact for a native record
  with its existing results. See [Tool recovery boundaries](#tool-recovery-boundaries)
  for how a later user turn handles missing results.

Foreign-agent events converted into user context are newly authored user
messages without ProviderData. A legacy or differently configured downstream
agent can therefore consume a native agent's output as ordinary context, which
is a semantic rebase rather than a native continuation. With
`WithPreserveForeignMessages(true)`, foreign records keep their roles and
ProviderData and follow the same replay rules as local messages. Keep the
native record when recovering unfinished tool calls.

#### Switching models

For completed history, selecting another Responses model sends the saved native
items in order, including item IDs and encrypted reasoning. The target service
determines whether it can reuse those items. Its errors are returned to the
caller. The framework does not infer account or deployment identity from model
names or base URLs, or retry by removing encrypted reasoning.

For a target that rejects encrypted reasoning from other models, configure
`responses.New(name, responses.WithCrossModelReasoningPolicy(responses.CrossModelReasoningPolicyOmitEncryptedContent))`.
On every request this omits only `encrypted_content` from reasoning items whose
stored producer model name differs from the target name. IDs, summaries and
tool rounds are replayed in order. The target loses access to the omitted
reasoning. It must accept the remaining reasoning item without ciphertext.
If it resolves the item by ID, it may return HTTP 400 when the original
response used `store=false` (the adapter default). The original session stays intact.
The zero-value policy, `CrossModelReasoningPolicyReplay`, replays every item intact.
The omission policy compares configured model names. A business that knows a
same-name route has changed can edit the detached native payload in a
`BeforeModel` callback for that request.
Configure both target adapters when this behavior is needed in both directions.
The option does not relax pending tool recovery checks.

To keep video context, continue with a Responses model that supports the
same video mode. When converting Responses history, the built-in Chat
Completions and Gemini adapters reject these items before sending a request.

- A user video reference (`AssetID` or `FileID`), even if the model never read it.
- A `video_metadata_call`, a `video_read_call`, or the output of either call.
- An audio or video part in a function result, even alongside text.

For Chat batches, one such request prevents the entire batch from uploading.
The adapter leaves earlier messages intact. `Runner.Run` may have already
saved the new user message and does not roll it back if conversion fails.
Check the session before retrying to avoid duplicates. For a text-only
follow-up on another adapter, you can start a new session with a text summary.

Switching to the built-in OpenAI Chat Completions adapter uses the visible
messages and paired function calls and results in a request-local projection.
With `openai.WithOmitFileContentParts(true)`, both Chat requests and batch
inputs omit user file parts. File-only messages keep the usual filename hint.
Edits to visible text or tool arguments apply to that projection. Responses
reasoning, signatures and item IDs stay in the session. The adapter appends
missing HTTP(S) URL citations as plain links when the visible text still matches
the native text. Duplicate citations are emitted once. If a callback edits
the visible text, its edits take precedence over the stored citations. Clearing
the last visible content of a text-only reply omits that reply from Chat.
The adapter returns an error before HTTP for images in tool results, unsupported annotations and
messages that follow a function call in the same output. Those cases need
content, metadata or ordering that this conversion cannot preserve.
Switching back replays the original Responses items and converts the
intervening Chat messages and tool rounds without Chat-specific reasoning.
Completed tools are replayed as history. Chat omits paired native tool search
calls and outputs, including client results stored on tool messages. Ordinary
function calls and their results remain in the conversation. The Chat tool
list comes from the current request after filtering, including deferred
registrations. A temporary tool returned only by an earlier search stays out
of that list. Switching back to Responses replays the saved search items.
If a new call requires a handler-selected executor from a previous run, it
must be searched again before execution.

If a Chat tool call has empty or
whitespace-only arguments, the Responses request sends `{}` for that call
and preserves its recorded result and call ID.

LLM flows and Graph LLM nodes allow adapters implementing
`model.ProviderHistoryConsumer` to handle the protocols they declare. Other
adapters require an exact protocol and producer model match for native history.
Wrappers that support protocol conversion should forward the capability only
when every possible target supports it. For model switching through Runner or
Graph, use versions of both the root module and the Responses adapter that
support this capability.

Flows and Graph nodes allow callbacks to edit ProviderData on a completed
response before it is stored. When a callback edits the native payload, its
regenerated `ToolCalls` determine current execution and the same payload
supplies subsequent wire input. Native item structure and call/result pairing
remain validated. Before-model callbacks edit a detached
copy of native history for the current model request. Before-tool
callbacks receive separate execution arguments, so in-place edits and
`ModifiedArguments` affect the current tool call without rewriting ProviderData. The
next model request sends ProviderData and pairs the result with the same call ID.
Legacy responses keep the existing callback override behavior. Graph state
copies, checkpoints, and cache keys preserve native records. Direct callers of
other adapters must also avoid passing native records they cannot consume. A
switch to another endpoint using the same model name is the application's
responsibility; endpoint/account identity is not encoded in this record.
Built-in failover and hedge wrappers require native candidates to share the
same protocol and configured model name; a hedge logical name must also match.
Mixed native routing fails at construction instead of falling back to a lossy
representation.

### Tool recovery boundaries

**Runner with an LLMAgent.** With `agent.WithResume(true)`, the agent checks
a pending native tool response against the first selected model before it
executes any of the tools. Resume and the following model request share that
selection. A `ToolCalls` edit can change the resumed execution arguments.
The following request still sends the
saved ProviderData payload. A different protocol or configured model name fails
before tool execution. Legacy Chat recovery keeps its existing execution
order.

**Known limitation of explicit resume.** For ordinary function calls, Runner only handles a
final persisted assistant event containing tool calls. It does not scan
earlier events for missing function results.
For example, if a response calls A and B and only A's result was persisted as
a separate event before a crash, explicit resume reports B's missing result
before sending a Responses request.

A new top-level user message in the same session lets Runner and LLMAgent continue after
an interruption. For ordinary native function calls, the outgoing request keeps
real results, including empty results and late results that can be attributed
to a call unambiguously. It adds a `function_call_output` for each missing
result stating that its execution status is unknown. The framework neither
reruns those calls nor writes the placeholders to the session. This also
works for existing sessions with a retained tool call and no recorded result.
Wrappers must forward `model.ProviderDataProjector` so the framework can pair
results with the IDs in the native record. For tool namespaces, wrappers must
also forward `model.ProviderDataRequestProjector` to resolve registered names.

An empty explicit resume continues to handle the current pending round as
described above. If an older incomplete round has already been superseded by a
later user message, its missing results are repaired in the outgoing request
without rerunning its calls. [Client video calls](#completion-and-replay)
without results are omitted. Chat and `tool_search` keep their existing
behavior. Direct adapter calls and Graph LLM nodes
continue to validate the history supplied to them.

Session persistence and business side effects are separate operations. A
successful tool side effect followed by a crash before its result is stored
can execute again on resume; use business idempotency where needed. Session
write errors are not transactional execution barriers in the existing Runner:
a failed tool-call event write can still be followed by tool execution. Do not
interpret a final answer as proof that all session events were durably stored.

**Graph checkpoints.** Resuming at a tools node executes the pending calls.
The graph chooses the model when it next reaches an LLM node. Once a
checkpoint contains the tool results, recovery from that checkpoint uses the
stored results. For example, if the next model returns HTTP 400, resuming the
latest checkpoint retries the model call with the same call IDs and results.
Use `graph.CheckpointRef{LineageID: id, Namespace: ns}.ToRuntimeState()` to
resume the latest checkpoint in that lineage and namespace.
Explicitly replaying a checkpoint taken before the tools node can execute
those calls again. A crash after an external side effect and before its
result is checkpointed also requires tool-side idempotency for safe retries.

The default token counter estimates serialized native payload size. It cannot
measure the provider's decrypted reasoning tokens. Custom counters must account
for native state themselves; context limits still need provider-side enforcement.
The payload and its display projection use additional session storage. No
compression or deduplication of the native payload is performed in this version.

## Compatibility

The existing non-native model path keeps its defaults. Messages without
ProviderData keep their request projection, JSON encoding, persistence,
routing, and Graph cache keys. Registering a Responses model that is never
selected does not change a legacy session. `model.Message`, `model.Info`,
`model.Video` and `session.Summary` gained fields, so code that builds
them with positional composite literals
must switch to keyed fields. This is a source-compatibility exception even for
applications that do not select Responses. An empty `Info.ProviderDataProtocol` is
omitted from JSON, preserving the existing encoding for legacy models.

An older framework that reads and rewrites a session containing ProviderData
can discard the unknown `provider_data` field. Do not route native sessions
through older writers; readers that reject unknown JSON fields also need to be
upgraded. Preserving opaque bytes does not make a new native item type
compatible with an old adapter reader. Upgrade every reader and writer that can
access the same sessions to versions that understand `provider_data`. An older
binary may strip ProviderData, so resuming that history through the old binary
cannot be promised.

Upgrade the root module and `model/openai/sdkv3` together for
[invalid function arguments](#invalid-function-arguments). Older readers that
require every argument string to contain a JSON object can reject the entire
history even after the model sends a corrected call. During a rolling upgrade
or rollback, route affected sessions to compatible readers while the original
call remains in the replayed history.

Resume Graph checkpoints with pending Responses tool calls only on workers
that validate arguments before running tool callbacks. Older workers may
run callbacks or execute tools with malformed arguments. Before a full
rollback, let compatible workers finish processing these calls.

This adapter requires a root module version containing `Message.ProviderData` and
`Info.ProviderDataProtocol`. Tool search additionally requires a root version
containing `model.ProviderActionCompleter`, `model.ProviderDataRequestProjector`,
and `tool.ToolSetDescriber`. Video support requires `model.Video.AssetID`,
`model.Video.FileID`, `session.Summary.VideoRefs`, the video-aware history
reader and request-dependent
built-in tool detection in the root module. The keyword handler uses the shared lexical scoring
package `internal/toolsearch/lexical` from the root module. The examples above also
use `tool/deferred`. Pin the adapter to the root release that contains its
internal dependencies. Repository-relative
`replace` directives support local development only; downstream consumers
must resolve a compatible root version
because dependency modules' `replace` directives are not inherited. Publish
the compatible root module first, update this module's required root version,
and verify an external consumer without a root-module `replace` before
publishing the adapter module. See the [v3 module release notes](../README.md)
for the module and SDK version relationship and tag format.

## Configuration and lifecycle

`WithBaseURL` configures a compatible API endpoint. When `WithAPIKey` is
omitted, the SDK reads `OPENAI_API_KEY`. When `WithBaseURL` is omitted, the SDK
reads `OPENAI_BASE_URL`.
`WithStore(true)` changes remote storage only; the adapter still sends full
history. The caller owns its session service and must keep draining the
response channel or cancel the request context. The runnable examples pass an
explicit in-memory session and close it when the process exits. User-level
setup is in the
[English model guide](../../../../docs/mkdocs/en/model.md#openai-responses-api)
and the
[Chinese model guide](../../../../docs/mkdocs/zh/model.md#openai-responses-api).

Terminal API failures preserve the reported error code and, for stream error
events, the parameter name in `Response.Error.Code` and `Response.Error.Param`.
Missing values remain nil; an error without a message uses a fallback message.
For an HTTP API error without a nonblank provider message, the fallback
reports the HTTP status without exposing the raw response body.
HTTP errors and nested stream errors preserve the provider's error type
except for `stop_agent_error` and `agent_callback_error`. The framework reserves
these for intentional stops and agent callback failures. The adapter maps both
to `api_error` and keeps the other diagnostics.

Both `{"error":{...}}` and `{"type":"error","error":{...}}` stop the stream.
For `type: "error"`, a nonblank string `response.status` takes precedence.
The adapter then uses `response.error.message` and `response.error.code`,
falling back to a status-specific message when needed. Without a usable status,
any usable top-level `message`, `code`, or `param` takes precedence over the
entire nested error. Otherwise the adapter reads `message`, `type`, `code`, and
`param` from `error`, as it does for an untyped frame.

These fields are case-sensitive. Whitespace-only strings count as missing.
Nonblank strings keep their original whitespace. A numeric `code` retains its
exact text, so `1.20e+3` becomes `"1.20e+3"`. Other values are ignored independently.

Nested error handling is limited to frames up to 16 KiB. For larger frames or
when the nested object has no usable `message`, `type`, or `code`, the adapter
keeps the original missing-type or generic stream error.

`WithExtraFields` and `Request.ExtraFields` accept ordinary dot-separated JSON
paths for additional parameters such as `reasoning.summary` and `tool_choice`.
Colon prefixes and backslash escapes are rejected. Managed model, input, tool,
storage, and continuation fields stay protected.

For example, setting `"tool_choice": "none"` for one request overrides a
model default of `"tool_choice.type": "web_search"` without changing the
declared tools. See [tool choice precedence](#choosing-a-subset-of-tools).

The exact field `include` is additive, unlike other extra fields where a
request value replaces a model value. A missing value, nil, or an empty list
adds no names. Any other value must be an array of nonempty strings, given as `[]string`, a
decoded `[]any` of strings, or another slice or array of a string type. A Go
string or byte slice is rejected. The adapter copies those names and does not
modify the caller's maps or arrays. The wire value is
`reasoning.encrypted_content`, then names from the model option, then names
from the request, without duplicates; the first occurrence wins. High-level
fields cannot remove `reasoning.encrypted_content`. Nested, indexed, and alias
include paths are rejected before the request is sent. Supplying an include
name does not add logprobs mapping, hosted tools, or server-managed
conversation state.

```go
m := responses.New(modelName, responses.WithExtraFields(map[string]any{
    "include": []string{"message.output_text.logprobs"},
}))
// Request.ExtraFields["include"] can add further names for one call.
```

This adapter does not expose callbacks for native SDK requests, responses, or
stream events. Use the framework's model and tool callbacks for their supported
operations; Chat Completions SDK callbacks do not apply to this adapter. The
native-history mutation constraints above still apply to framework callbacks.
Low-level `WithOpenAIOptions` can bypass validation, including by replacing
`include`, so callers that use it must preserve the managed-state contract
themselves.

### Request headers and model wrappers

For a header that stays the same during one Runner invocation, pass a run
option rather than wrapping the model:

```go
events, err := r.Run(ctx, userID, sessionID, message,
    agent.WithModelRequestHeaders(map[string]string{"X-Request-ID": requestID}))
```

Here `agent` is the root module's `agent` package. For a header that changes
with each model call, pass a callback to `llmagent.WithModelCallbacks` when
constructing the agent. Set just the key you own to preserve run-level
headers such as `X-Request-ID`:

```go
callbacks := model.NewCallbacks().RegisterBeforeModel(
    func(ctx context.Context, args *model.BeforeModelArgs) (*model.BeforeModelResult, error) {
        if args.Request.Headers == nil {
            args.Request.Headers = make(map[string]string)
        }
        args.Request.Headers["X-Step-ID"] = newStepID(ctx) // supplied by the application
        return nil, nil
    },
)
```

Neither approach wraps the model or changes its optional capabilities.

If a wrapper is needed, embedding `model.Model` exposes only
`GenerateContent` and `Info`. Forward capabilities deliberately:

| Capability not forwarded | Observable effect |
| --- | --- |
| `ProviderDataProjector` | An `AfterModel` edit to the native payload fails because its display fields cannot be rebuilt. Missing native function results after an interruption also lose their request-only placeholders. |
| `ProviderDataRequestProjector` (basic projector still present) | Ordinary function calls can still be projected. The Responses adapter needs the original request's tool bindings to project namespaced calls. |
| `ProviderHistoryConsumer` | Completed native history must match the current protocol **and** producer model name; same-protocol history from a different model no longer suffices. |
| `ProviderActionCompleter` | A model response requesting client tool search ends the invocation with an error; ordinary responses do not require this capability. |

A router should advertise only history protocols every candidate supports.
Do not send a client search to an arbitrary candidate: its handler, tool
bindings and the wrapper's authorization must agree with the route that
produced the action. If a wrapper implements `model.IterModel`, the flow
prefers `GenerateContentIter`; apply the wrapper's policy there too, or leave
that optional method out.

## Testing

Adapter unit tests stay in this module. Runner, Graph, and Session integration
tests live in `test/openairesponses`, within the repository's separate E2E module.
From the repository root, run:

```sh
(cd model/openai/sdkv3 && go test ./...)
(cd test && CGO_ENABLED=1 go test ./openairesponses)
```

Both modules require Go 1.25 or newer. The integration tests also require a C
compiler for SQLite. They use local HTTP fixtures and real SQLite close/reopen
cycles, without API credentials or live model calls.
