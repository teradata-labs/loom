# Images in Tool Results

> Reference for tool authors. Requires a Loom build that includes `shuttle.Image`.

A tool can return pictures for the model to look at — a screenshot, a rendered
chart, a scanned page — next to its text result. The model receives them as
image content, not as base64 text.

## Status

- ✅ `shuttle.Result.Images`: any Go tool can return images.
- ✅ MCP tools: image items in an MCP tool result are sent as images.
- ✅ Providers: Anthropic, Bedrock (Invoke, SDK and Converse paths), OpenAI,
  Mistral and HuggingFace (through the OpenAI client), Gemini, Ollama.
- ⚠️ Azure OpenAI: images are not sent (this client sends no images on user
  turns either). The tool's text still reaches the model.
- 📋 Images are not persisted. A session read back from storage has the tool
  result's text only; see [Limitations](#limitations).

## Returning Images From a Tool

Set `Images` on the result. `Data` is standard base64 with no `data:` prefix.

```go
func (t *ScreenshotTool) Execute(ctx context.Context, params map[string]interface{}) (*shuttle.Result, error) {
	png, err := t.capture(ctx)
	if err != nil {
		return nil, err
	}
	return &shuttle.Result{
		Success: true,
		Data:    map[string]interface{}{"window": "Notes", "width": 1280, "height": 800},
		Images: []shuttle.Image{{
			MediaType: "image/png",
			Data:      base64.StdEncoding.EncodeToString(png),
		}},
	}, nil
}
```

Keep a short text description in `Data` as well: it is what remains of the
result once the images are gone (after a reload, or on a provider that cannot
take images).

### Accepted Images

`shuttle.CheckImage` decides what is sent:

| Rule | Value |
|------|-------|
| Media types | `image/png`, `image/jpeg`, `image/gif`, `image/webp` |
| Largest image | `shuttle.MaxImageBytes` (5 MB decoded, Anthropic's per-image limit) |
| Images per result | `shuttle.MaxImagesPerResult` (8) |

An image that fails a rule is left out, and a line such as
`image 2 not shown: image media type "image/tiff" is not one of …` is added to
the tool result's text so the model knows a picture was returned but not shown.

## MCP Tools

An MCP tool result's `image` items become images on the result. In the text
the model also receives, such an item keeps its `type` and `mimeType` and has
`"attached": true` in place of `data`. An image item that fails
`shuttle.CheckImage` stays in the text as before.

## How Each Provider Receives Them

On the tool row (`Role: "tool"`) `Message.ContentBlocks` holds the images only;
the text is always `Message.Content`. `appendMessage` bounds `Content`
(the persist-time row bound) after the images are attached, so the text is
never duplicated into a block where the bound would not reach it.

| Provider | Wire form |
|----------|-----------|
| Anthropic, Bedrock Invoke, Bedrock SDK | `tool_result` content becomes blocks: the text, then each `image` block |
| Bedrock Converse | `toolResult` content: the text or JSON block, then `image` blocks (raw bytes, format `png`/`jpeg`/`gif`/`webp`) |
| OpenAI (and clients built on it) | `tool` messages carry text only, so a `user` message with `Images returned by tool call <id>:` and `image_url` data URLs follows the run of tool messages |
| Gemini | a `user` content with the same label and `inlineData` parts follows the run of function responses |
| Ollama | the `images` field of the tool message (or of the inlined user message on the non-native tool path) |

The Converse change also fixes user-turn images on that path, which were sent
with base64 text as bytes and a `image/png`-style format that Converse rejects.

## Context Estimate

The context estimate counts an image by its pixel size, read from the image
header (PNG, JPEG, GIF): about width × height / 750 tokens, at most 1,600 — the
range Anthropic documents, since providers scale large images down. A WebP or
URL image, or one whose header cannot be read, counts as 1,600. The base64 is
never counted as text. This applies to images on user turns too.

## Limitations

- Images live on the in-memory row only, like images on a user turn
  (`ChatWithContentBlocks`). `shuttle.Result.Images` is not marshaled, so the
  stored `tool_result` and message rows do not hold them, and a session
  reloaded from storage sends the text alone.
- Every image stays in the context until the conversation is folded. A tool
  that returns a screenshot on every call grows the context by up to about
  1,600 tokens per call; rows are never rewritten in place (cache stability),
  so older images are not dropped early.
- Azure OpenAI does not send images (see Status).
- Nothing outside the Go process can attach images yet: there is no proto field
  for images on a tool result.
