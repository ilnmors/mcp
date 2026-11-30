# Model-facing usage contract

The runtime source of truth is `src/ilnmors_mcp/usage.py`, not this Markdown file. Each domain sends its short guide in the MCP initialize result's `instructions` field, before any tool search. Open WebUI stores `client.instructions` and appends them to the model system message when the selected server connects. Tool descriptions provide a fallback for other clients.

1. Identify the domain from its service map. Kaneo is PIM TODO/Kanban, not a notes service.
2. Search the service using `tools_search`; inspect an exact returned name to obtain its schema.
3. Invoke `service_read` or `service_write` with that exact `tool_name` and matching `arguments`. Native service names are router targets in compact mode.
4. Use the exact client-exposed prefixes. With client-side deferred tools, use its `search_tools`/`call_tool` mechanism to discover/call the wrappers first.
5. Follow returned continuation fields. Never guess identifiers or silently skip truncated pages.
6. Finish with a user-visible result or specific blocker.

Missing MCP functions are not file paths and cannot be recovered by `display_file`, note search or chat search. If the connector is absent, report that it must be selected/connected and stop.

Search results carry `next_action`. Zero matches may be broadened once to the service name, then reported as unavailable. Wrong-domain errors identify the domain; wrong-router errors name the correct router. Argument errors allow one schema-based correction. Auth/permission errors carry `terminal=true`: make no further tool calls for this task and return a final answer explaining the blocker; uncertain writes require checking state before any retry. Error envelopes include `repeat_unchanged=false`. This is advisory guidance; no account-global retry lock is introduced because independent chats must remain independent.

For real files, discover `oxicloud_file_transfer_info`. Open WebUI attachments need the selected OxiCloud File Transfer Workspace Tool; other agent clients can use the raw-byte endpoint/streaming CLI. Never send whole-file base64 through a model prompt. See `file-transfer.md`.

Instructions do not add an unselected server's tools to a client request. Health success is not exhaustive capability validation. No client/global model setting is changed by these instructions.

## Search indexing and names

Tool IDs remain backward compatible. Search tokenizes service, resource and action regardless of underscores, order, singular/plural or the supported English/Korean aliases. For example, `oxicloud_files` includes file writes, `슈어 거래 추가` finds `sure_transaction_create`, and `마스토돈 글 작성` finds `mastodon_status_create`. Upload indexing is limited to implemented file-transfer capabilities; it does not invent Immich/Mastodon media upload.

Use `access=write` to find writes directly. Every search response includes `service_counts` for the complete scope-visible service inventory, `caller_scopes` and the query/access filter. A filtered page is not a complete capability list. Broad discovery defaults to10records but may return fewer complete records to respect the output budget; always follow `has_more` and `next_offset`.

Each result retains its original `name` and complete input schema, and adds `_meta.display_name`, `canonical_name`, `aliases`, `access` and `call_via`. Consistent aliases such as `linkding_bookmark_create` resolve to the existing `linkding_create_bookmark`; aliases do not create duplicate registered capabilities or bypass router permissions.
