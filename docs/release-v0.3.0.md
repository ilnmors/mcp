# v0.3.0

The gateway adds scoped agent access keys and practical read/write tools across all 12 integrated services. Production clients can discover 189 native capabilities through a compact 16-tool catalog rather than receiving every schema upfront.

- Issue, list and revoke personal or trusted-bridge access keys in the OIDC self-service UI. Stored keys are digest-only, with domain/read/write scopes and optional expiry.
- Discover service workspaces, boards, collections, albums, tags, timelines and repository contents; use supported mutations for tasks, DAV resources, documents, bookmarks, photos, recipes, shopping and operations.
- Return consistent error/empty-page results, preserve continuation metadata and enforce output budgets without silently skipping results.
- Add Prometheus range/metadata queries and privacy-filtered Loki LogQL queries. Prometheus TSDB management writes require its separately enabled admin API.
- Reduce initial model schemas with per-domain health/search/read/write routers. Broad discovery returns names/descriptions; an exact match returns the full argument schema. Read-only keys cannot discover or execute writes.
- Describe Kaneo explicitly as the PIM TODO/Kanban service and accept common discovery spelling aliases. Clients must still select/attach PIM to the model request.
- Correct the BookStack health probe, retain normal DAV 207 handling, and return UID-based OxiCloud event/contact paths after creation.
- Add OxiCloud binary create/update plus authenticated raw-byte file transport, a streaming agent/CLI client and an Open WebUI attachment toolkit. File bytes bypass model context.
- Deliver bootstrap instructions in MCP initialize, plus next-action routing/recovery hints and explicit terminal credential errors.
- Install a quote-free container healthcheck CLI.

Validation: 272 pytest cases passed. Live app checks confirmed Kaneo workspace/project/column/task/detail reads, compact discovery, scoped access checks and healthy container startup. Backend writes are regression-tested with mocked HTTP; this is not a claim that every production mutation was executed. Client-side connection selection and conversation compaction remain client responsibilities.

Deployment: set `ILNMORS_MCP_COMPACT_TOOLS=1` to use the compact catalog and `HealthCmd=ilnmors-mcp-healthcheck` for the dedicated health probe. Existing legacy bridge authentication is retained during migration. Public UI routes still do not expose the internal MCP endpoint.

Discovery now supports bilingual service/resource/action indexing, singular/plural names, consistent aliases, read/write filters and scope-visible service counts. Existing tool IDs stay compatible.
