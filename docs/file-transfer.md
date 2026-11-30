# File transfers

File bytes must not be passed through a model prompt. Any service may register transfer kinds (see the generic registry below and the "Transfer kinds" table in `tools.md`); discover them with the read tool `<service>_<resource>_transfer_info_get` and never send base64. OxiCloud has two paths of its own:

- `oxicloud_file_bytes_create` / `oxicloud_file_bytes_update`: strict base64 for small programmatic payloads, bounded by `webdav_max_bytes` (default512KiB). Existing `oxicloud_file_bytes_read` returns bounded download chunks.
- `GET` / `PUT /mcp/pim/files/<path>`: authenticated raw bytes for actual files. Use the same Bearer access key and identity as the PIM MCP connection. These internal routes are absent from the public UI listener.

`oxicloud_file_transfer_info_get(path)` returns the endpoint and client instructions. The raw transport is an HTTP companion to MCP; an MCP-only client does not automatically upload local files or dereference returned file links.

## Generic transfer registry

Any service can expose raw-byte transfers without new routes. It registers handlers for a named kind (e.g. `outline/attachment`, `readur/document`) once at startup:

```python
from . import transfers

transfers.register_upload(service, kind, handler, *, domain, max_bytes, content_types=None)
transfers.register_download(service, kind, handler, *, domain)
```

- The **upload handler** is awaited as `handler(cfg, user, params, filename, content_type, size, chunks)` where `params` is the query-string dict (`str → str`), `chunks` is an async iterator over the spooled body and `size` its total byte count. It runs under the service's per-user credentials and returns a JSON-serialisable dict (echoed to the client with `ok: true`).
- The **download handler** is awaited as `handler(cfg, user, params)` and returns `transfers.DownloadResponse(chunks=async_iter, status=200, content_type=…, content_length=…, filename=…, headers={…})` so large files stream. `headers` may pass through `ETag`, `Content-Range`, `Accept-Ranges` and `Last-Modified` only. Error statuses other than 200/206 are reported to the client without a body.

One route serves every registration:

```
GET  /mcp/<domain>/transfer/<service>/<kind>?<params>   (read scope)
PUT  /mcp/<domain>/transfer/<service>/<kind>?<params>   (write scope)
```

The route reuses the shared checks: authenticated MCP key, domain membership, read vs write scope (GET needs read, PUT needs write), the identity-mismatch rule for forwarded Open WebUI identities on personal keys, the per-kind `max_bytes` size limit and the `content_types` allow-list. Upload filenames come from the `X-File-Name` header (percent-encoded) or the `filename` query param, and are reduced to a safe single component. Error bodies are static (`unauthorized`, `forbidden`, `identity_mismatch`, `not_found`, `unsupported_media_type`, `invalid_content_type`, `invalid_or_excessive_length`, `payload_too_large`, `length_mismatch`, `invalid_params`, `transfer_failed`, `download_failed`); request bodies are never echoed or logged.

Uploads are rejected on the declared `Content-Length` before reading, and mid-stream once the limit is exceeded; the body is spooled to a private temp file so handlers see a known length and a fully validated payload. Downloads always stream.

`transfers.transfer_info(service, kind, params_doc)` builds the JSON response for a service's discoverable `<service>_<resource>_transfer_info_get` read tool: endpoint, methods, required params, upload limits and the CLI usage.

## External agent/CLI client

Install the package, then supply an issued key using `ILNMORS_MCP_ACCESS_KEY` or a mode0600 `--key-file` outside a backed-up workspace. Never put a key in command arguments.

```sh
ilnmors-mcp-file --url http://localhost:8090 upload ./document.pdf documents/document.pdf
ilnmors-mcp-file --url http://localhost:8090 download documents/document.pdf ./downloaded.pdf
```

Registered kinds are uploaded and downloaded generically; parameters repeat:

```sh
ilnmors-mcp-file --url http://localhost:8090 upload --service readur --kind document --domain knowledge --param folder=reports ./scan.pdf
ilnmors-mcp-file --url http://localhost:8090 download --service readur --kind document --domain knowledge --param id=42 ./scan.pdf
```

With `--service`/`--kind`, the positional argument is the local file only. `--domain` may be omitted: the CLI probes the known domains in order and a `404` (kind not registered there) moves it on, so any real answer is final. Generic downloads publish atomically like the OxiCloud ones (`--overwrite` to replace); uploads report local SHA-256 and size plus server-returned fields.

Remote creates use `If-None-Match: *` and never overwrite. To replace a remote file, pass its current strong quoted ETag through `--etag`. Local downloads publish atomically and refuse an existing target unless `--overwrite` is supplied. The client reports SHA-256, size and ETag without printing the file body. Legacy/bridge callers may supply identity through `ILNMORS_MCP_USER_EMAIL` and `ILNMORS_MCP_USER_ROLE`; personal keys keep their bound identity.

## Open WebUI attachments

Import `examples/openwebui_file_transfer.py` as administrator-managed Workspace Tool `homelab_file_transfer`. Configure its `MCP_BASE_URL` to the internal gateway origin, then select the toolkit for the conversation. It can reuse a matching enabled PIM bearer connection that the requesting user may access; an explicit revocable bridge key can be configured instead. It does not expose keys to the model.

- `upload_attachment_to_oxicloud(attachment_id,path,etag="")`: chooses an actual current-chat attachment, verifies the requesting user's file access and streams the original bytes directly. No arbitrary local path is accepted.
- `download_oxicloud_file(path)`: streams into private temporary storage, saves with Open WebUI's file handler without indexing/LLM processing, emits a file attachment and returns its authenticated download link.

The toolkit receives `__files__`, `__user__` and request context from Open WebUI. Open WebUI may independently preload extracted attachment text into the model; transferring bytes here does not disable that client feature. For transfer-only conversations, review its Preload Files setting. No model or global context setting is changed by this toolkit. Selecting only the PIM MCP connection does not attach a Workspace Tool automatically. Files returned to Open WebUI retain that application's access control. A personal MCP key that belongs to someone other than the forwarded user is rejected by the raw transport.

## Limits and operational behavior

Raw uploads and the Open WebUI companion default to512MiB. Configure `oxicloud.transfer_max_bytes` server-side to change the raw upload cap. Uploads are fully size-checked before the backend PUT, and privately spool outside the workspace. GET responses stream and can carry a single `Range: bytes=start-end` plus optional `If-Match`. Backend redirects are not followed. Failed transfers return status-only errors without upstream bodies or secrets. Temporary transfer files are removed at completion/failure.

The OxiCloud endpoints above implement OxiCloud file storage only. Other services (Outline, BookStack, Linkding, Immich, Readur, Sure, Tandoor, Mastodon, Forgejo) register their own kinds through the generic registry; each kind has its own upstream limits and its own info tool.
