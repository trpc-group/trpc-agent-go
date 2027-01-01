## Returning a tool image to Chat Completions

`demo_image_tool` generates a PNG in memory. The
[`ToolResultMessages` callback](main.go) sends the model a short tool receipt
and a user message containing the caption and image. The model can then
describe the image without a `BeforeModel` callback.

### How to run

From the repository root, configure a Chat Completions endpoint and a model
that supports tool calls and image input.

```bash
cd examples
export OPENAI_BASE_URL="your-openai-compatible-base-url"
export OPENAI_API_KEY="your-api-key"
export MODEL_NAME="your-model-name"

go run ./callbacks/imagetool
```

The assistant should describe a solid blue image.

### Adapting the callback

1. Check `in.ToolName` and the type of `in.Result`. Return `nil, nil` to keep
   the default message for other tools.
2. Copy `in.DefaultToolMessage` to preserve the tool name and call ID.
   The default JSON for this tool includes the PNG bytes as Base64.
   Replace `Content` with a short receipt so the model receives the image
   only once. Keep any metadata the model needs.
3. Add the raw bytes to a `RoleUser` message with
   `userMsg.AddImageData(result.Data, "", result.Format)`. The OpenAI adapter
   encodes the bytes as a data URL. If you set `userMsg.ToolID`, use
   `in.ToolCallID`.
4. Return `[]model.Message{receipt, userMsg}` for this call. For parallel calls,
   the framework sends all matching tool receipts before the attached messages.
