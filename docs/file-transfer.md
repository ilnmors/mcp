# File transfers

File bytes must not be passed through a model prompt. OxiCloud has two paths:

- `oxicloud_file_create_bytes` / `oxicloud_file_update_bytes`: strict base64 for small programmatic payloads, bounded by `webdav_max_bytes` (default512KiB). Existing `oxicloud_files_read_bytes` returns bounded download chunks.
- `GET` / `PUT /mcp/pim/files/<path>`: authenticated raw bytes for actual files. Use the same Bearer access key and identity as the PIM MCP connection. These internal routes are absent from the public UI listener.

`oxicloud_file_transfer_info(path)` returns the endpoint and client instructions. The raw transport is an HTTP companion to MCP; an MCP-only client does not automatically upload local files or dereference returned file links.

## External agent/CLI client

Install the package, then supply an issued key using `ILNMORS_MCP_ACCESS_KEY` or a mode0600 `--key-file` outside a backed-up workspace. Never put a key in command arguments.

```sh
ilnmors-mcp-file --url http://localhost:8090 upload ./document.pdf documents/document.pdf
ilnmors-mcp-file --url http://localhost:8090 download documents/document.pdf ./downloaded.pdf
```

Remote creates use `If-None-Match: *` and never overwrite. To replace a remote file, pass its current strong quoted ETag through `--etag`. Local downloads publish atomically and refuse an existing target unless `--overwrite` is supplied. The client reports SHA-256, size and ETag without printing the file body. Legacy/bridge callers may supply identity through `ILNMORS_MCP_USER_EMAIL` and `ILNMORS_MCP_USER_ROLE`; personal keys keep their bound identity.

## Open WebUI attachments

Import `examples/openwebui_file_transfer.py` as administrator-managed Workspace Tool `homelab_file_transfer`. Configure its `MCP_BASE_URL` to the internal gateway origin, then select the toolkit for the conversation. It can reuse a matching enabled PIM bearer connection that the requesting user may access; an explicit revocable bridge key can be configured instead. It does not expose keys to the model.

- `upload_attachment_to_oxicloud(attachment_id,path,etag="")`: chooses an actual current-chat attachment, verifies the requesting user's file access and streams the original bytes directly. No arbitrary local path is accepted.
- `download_oxicloud_file(path)`: streams into private temporary storage, saves with Open WebUI's file handler without indexing/LLM processing, emits a file attachment and returns its authenticated download link.

The toolkit receives `__files__`, `__user__` and request context from Open WebUI. Open WebUI may independently preload extracted attachment text into the model; transferring bytes here does not disable that client feature. For transfer-only conversations, review its Preload Files setting. No model or global context setting is changed by this toolkit. Selecting only the PIM MCP connection does not attach a Workspace Tool automatically. Files returned to Open WebUI retain that application's access control. A personal MCP key that belongs to someone other than the forwarded user is rejected by the raw transport.

## Limits and operational behavior

Raw uploads and the Open WebUI companion default to512MiB. Configure `oxicloud.transfer_max_bytes` server-side to change the raw upload cap. Uploads are fully size-checked before the backend PUT, and privately spool outside the workspace. GET responses stream and can carry a single `Range: bytes=start-end` plus optional `If-Match`. Backend redirects are not followed. Failed transfers return status-only errors without upstream bodies or secrets. Temporary transfer files are removed at completion/failure.

This implements OxiCloud file storage. Immich originals, Outline/BookStack attachments, Mastodon media and Forgejo release assets have separate upstream APIs and are not made available by these OxiCloud endpoints.
