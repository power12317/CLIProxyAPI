# Experimental video reads with Codex OAuth

Enable `multimedia.codex-video: true` in a v8 configuration on a single CPA instance with authenticated clients and a locally registered ChatGPT Codex OAuth model. Keep it off unless you have permission to upload the recordings to the account selected by CPA. Use a dedicated OAuth pool: membership in a plan does not guarantee access to the Video Understanding app. This is not a general Files API or an MCP gateway.

## Reproduce with a synthetic clip

Generate an MP4 **on the client**. The proxy does not invoke FFmpeg or the Codex CLI.

```sh
ffmpeg -f lavfi -i color=blue:s=320x240:d=2 -f lavfi -i color=yellow:s=320x240:d=2 \
  -f lavfi -i color=magenta:s=320x240:d=2 -filter_complex '[0:v][1:v][2:v]concat=n=3:v=1:a=0' \
  -c:v libx264 control.mp4
```

Set `CPA_BASE_URL` to the CPA endpoint **including `/v1`** and `CPA_CLIENT_KEY` to a CPA client key. The example requires both variables so it cannot silently connect to another endpoint.

```python
import os
from pathlib import Path
from openai import OpenAI

client = OpenAI(base_url=os.environ["CPA_BASE_URL"], api_key=os.environ["CPA_CLIENT_KEY"], max_retries=0)
video = client.files.create(file=Path("control.mp4"), purpose="user_data")
try:
    response = client.responses.create(
        model="gpt-6.3-astra",
        tools=[{"type": "video_read", "execution": "server"}],
        input=[{"role": "user", "content": [
            {"type": "input_video_reference", "file_id": video.id, "execution": "server"},
            {"type": "input_text", "text": "Inspect seconds 0 to 6 at 2 fps. Name the colors in order and give transition times."},
        ]}],
    )
    print(response.output_text)
finally:
    client.files.delete(video.id)
```

Expect blue, yellow and magenta, changing at 2 and 4 seconds. An HTTP 200 by itself does not establish that the model inspected the video.

## Request lifecycle and limits

The local store accepts MP4s up to 32 MiB with a 128 MiB shared staging budget, at most 1,024 files and a 15-minute lifetime. This is not a process-wide memory limit: active reads can retain their own references and decoded tool responses consume additional memory.

Each caller can stage up to 64 MiB and 64 files. Both caller and shared limits count uploads in progress. A caller at its limit receives HTTP 429 (`video_storage_quota_exceeded`); a full shared store returns HTTP 503 (`video_storage_full`). Delete unused files to release reservations for completed uploads.

Use an eligible Codex OAuth credential or an enabled Codex Server worker advertising `videoRead: true`. SIWC and Basispoints cannot execute hosted reads. An older worker must be upgraded before it can receive an attachment. The selected worker handles file upload, Apps reads and inference using its own account. A router cannot substitute a plugin executor or another provider. The proxy checks the final inference headers before uploading and on every subsequent turn. Do not override the selected account, bearer token or host. If upstream rejects file creation with 401 or 429 before any video bytes have been sent, normal credential refresh and failover apply. Once the upload starts, a failed read must not resubmit the recording to another account. A new client request is a separate operation.

- `POST /v1/files` stages MP4 bytes in memory, scoped to the authenticated principal and provider. The file ID works only on that instance. Configure sticky routing if needed. Deleting or expiring an ID prevents new lookups, not already running requests.
- The selected OAuth account receives the video only after the first inference request passes validation. Payload rules apply to each inference turn. Removing the video function or dropping or replacing video frames fails the request instead of producing a text-only answer.
- Reusing a local file ID in another request performs a new upload and may select another account. `DELETE /v1/files/{file_id}` removes only the local copy. It does **not** erase data already sent to OpenAI.
- CPA translates one server-side video tool into model-directed function calls. The selected account handles the upload, `video_understanding.video_view` reads and inference for a request. Frame data is supplied to subsequent turns. The returned usage totals include all inference turns; tool output is not a byte-for-byte replica of hosted OpenAI events.
- One hosted video per request, with user text and full history. Hosted reads extract frames only. Arbitrary URLs and local paths are not accepted. Other client tools may be declared alongside the hosted reader. Reserve the name `video_read` for the video tool. Up to four reads, twelve frames per read and 16 MiB of encoded images per request. These limits favor short clips.
- The upstream services are account-dependent and may change. A failed upload, unavailable tool or empty read is an error, not permission to answer without video evidence. A tool failure can occur **after** uploading the video. Do not enable this feature on a shared instance without reviewing caller identity, account routing, retention and logging policies.

## Transport and history

For `POST /v1/responses`, omit `stream` for JSON, or set `stream: true` for SSE. The same request can be sent as `response.create` over the downstream Responses WebSocket after uploading the file over HTTP. An upstream HTTP video turn does not change the transport chosen for other requests. Do not use a WebSocket warmup or append frame to initiate a video read.

For follow-up turns submit the complete input array with the same reference, prior assistant messages and new user message. Do not send `previous_response_id` for these turns. A rejected incremental continuation (409) requires a full transcript. Client tools remain client-owned. Include their outputs with matching call IDs in the next request.

The direct bridge publishes read progress and answer deltas as a single response. Only `response.completed` indicates a successful stream. Check that the answer matches a known control video and that usage includes the read rounds. A disconnected stream must not be retried automatically after the upload started.

## Caller-managed input

For a client implementing frame extraction, declare `{"type":"video_read","execution":"client"}` and use `{"type":"input_video_reference","execution":"client","video_id":"clip"}` in the user content. Do not upload this file. The Codex adapter translates the model's video functions to client calls. Supply each `video_read_call_output` or `video_metadata_call_output` with the matching `call_id` and complete history. Frames need a timestamp and image data URL. Audio needs a start time and audio data URL, and requires a model that accepts audio. The adapter does not open a local path or run client programs.
