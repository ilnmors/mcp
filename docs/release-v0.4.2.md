# Release notes v0.4.2

Changes since 0.4.1.

## Client identity headers

- Forwarded caller identity uses only the client-neutral headers `X-Client-User-Email`, `X-Client-User-Role`, `X-Client-User-Name` and `X-Client-User-Id`. The former `X-OpenWebUI-User-*` headers are ignored; there is no compatibility alias.
- Bridge keys still authenticate the trusted client and require `X-Client-User-Email`; personal keys keep using their stored owner and role and ignore forwarded headers.
- Open WebUI sends the new names through its `FORWARD_USER_INFO_HEADER_*` environment variables. Update the client and the gateway together.
- The file-transfer companion (`examples/openwebui_file_transfer.py`) and the `ilnmors-mcp-file` CLI send the new names.
