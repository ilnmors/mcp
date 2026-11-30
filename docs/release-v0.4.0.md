# Release notes v0.4.0

Changes since 0.3.0. Tool counts: 0.3.0 had 189 unique tools, 0.4.0 has 324 (incl. the per-domain `mcp_health_check`; Readur configured).

## Renames

Rule: `<service>_<resource>[_<qualifier>]_<action>`, action last; plural resource for actions on many items (`list`, `search`, `find`, `query`), singular for one item (`get`, `create`, `update`, `delete`, ...). `edit` became `update`. There are **no aliases**: clients must rediscover names through `tools_search` (compact mode) or `tools/list`. Behaviour and arguments of renamed tools are unchanged (matched by description and argument set against HEAD).

78 tools were renamed:

| Old name | New name |
| --- | --- |
| `bookstack_book_tree` | `bookstack_book_tree_get` |
| `bookstack_books_create` | `bookstack_book_create` |
| `bookstack_books_delete` | `bookstack_book_delete` |
| `bookstack_books_get` | `bookstack_book_get` |
| `bookstack_books_update` | `bookstack_book_update` |
| `bookstack_chapters_create` | `bookstack_chapter_create` |
| `bookstack_chapters_delete` | `bookstack_chapter_delete` |
| `bookstack_chapters_get` | `bookstack_chapter_get` |
| `bookstack_chapters_update` | `bookstack_chapter_update` |
| `bookstack_get_page` | `bookstack_page_get` |
| `bookstack_page_find` | `bookstack_pages_find` |
| `bookstack_pages_create` | `bookstack_page_create` |
| `bookstack_pages_delete` | `bookstack_page_delete` |
| `bookstack_pages_update` | `bookstack_page_update` |
| `forgejo_actions_run_jobs` | `forgejo_actions_run_jobs_list` |
| `forgejo_commits_recent` | `forgejo_commits_list` |
| `forgejo_issue_comment_edit` | `forgejo_issue_comment_update` |
| `forgejo_issue_edit` | `forgejo_issue_update` |
| `forgejo_repo_edit` | `forgejo_repo_update` |
| `forgejo_tree_list` | `forgejo_tree_entries_list` |
| `immich_album_add_assets` | `immich_album_assets_add` |
| `immich_album_assets` | `immich_album_assets_list` |
| `immich_album_remove_assets` | `immich_album_assets_remove` |
| `immich_search_smart` | `immich_assets_search` |
| `immich_statistics` | `immich_statistics_get` |
| `immich_tag_assets` | `immich_tag_assets_list` |
| `immich_timeline_bucket` | `immich_timeline_bucket_get` |
| `immich_timeline_buckets` | `immich_timeline_buckets_list` |
| `kaneo_board_columns` | `kaneo_board_columns_list` |
| `kaneo_task_set_due_date` | `kaneo_task_due_date_set` |
| `linkding_create_bookmark` | `linkding_bookmark_create` |
| `linkding_delete_bookmark` | `linkding_bookmark_delete` |
| `linkding_get_bookmark` | `linkding_bookmark_get` |
| `linkding_search` | `linkding_bookmarks_search` |
| `linkding_update_bookmark` | `linkding_bookmark_update` |
| `loki_query_errors` | `loki_errors_query` |
| `loki_query_logql` | `loki_logql_query` |
| `loki_query_logs` | `loki_logs_query` |
| `mastodon_bookmarks` | `mastodon_bookmarks_list` |
| `mastodon_status_edit` | `mastodon_status_update` |
| `mastodon_timeline_home` | `mastodon_home_statuses_list` |
| `mastodon_timeline_local` | `mastodon_local_statuses_list` |
| `mastodon_timeline_public` | `mastodon_public_statuses_list` |
| `outline_collections_create` | `outline_collection_create` |
| `outline_collections_delete` | `outline_collection_delete` |
| `outline_collections_get` | `outline_collection_get` |
| `outline_collections_update` | `outline_collection_update` |
| `outline_documents_archive` | `outline_document_archive` |
| `outline_documents_create` | `outline_document_create` |
| `outline_documents_delete` | `outline_document_delete` |
| `outline_documents_unpublish` | `outline_document_unpublish` |
| `outline_documents_update` | `outline_document_update` |
| `outline_get_document` | `outline_document_get` |
| `outline_search` | `outline_documents_search` |
| `oxicloud_calendar_collections` | `oxicloud_calendars_list` |
| `oxicloud_calendar_list` | `oxicloud_events_list` |
| `oxicloud_contact_groups` | `oxicloud_contact_groups_list` |
| `oxicloud_file_create_bytes` | `oxicloud_file_bytes_create` |
| `oxicloud_file_create_text` | `oxicloud_file_text_create` |
| `oxicloud_file_transfer_info` | `oxicloud_file_transfer_info_get` |
| `oxicloud_file_update_bytes` | `oxicloud_file_bytes_update` |
| `oxicloud_file_update_text` | `oxicloud_file_text_update` |
| `oxicloud_files_read_bytes` | `oxicloud_file_bytes_read` |
| `oxicloud_files_read_text` | `oxicloud_file_text_read` |
| `oxicloud_files_stat` | `oxicloud_file_stat_get` |
| `prometheus_alerts` | `prometheus_alerts_list` |
| `prometheus_label_values` | `prometheus_label_values_list` |
| `prometheus_labels` | `prometheus_labels_list` |
| `prometheus_query_range` | `prometheus_range_query` |
| `prometheus_series` | `prometheus_series_list` |
| `prometheus_targets_down` | `prometheus_down_targets_list` |
| `sure_account_balances` | `sure_account_balances_list` |
| `sure_accounts_summary` | `sure_accounts_summary_get` |
| `tandoor_food_search` | `tandoor_foods_search` |
| `tandoor_mealplan_list` | `tandoor_mealplans_list` |
| `tandoor_mealplan_shopping_list` | `tandoor_mealplan_shopping_entries_list` |
| `tandoor_shopping_list` | `tandoor_shopping_entries_list` |
| `tandoor_unit_search` | `tandoor_units_search` |

## New tools per service

135 tools were added (excluding renames). Full signatures are in [tools.md](tools.md).

- **bookstack** (20): `bookstack_attachment_create`, `bookstack_attachment_delete`, `bookstack_attachment_get`, `bookstack_attachment_transfer_info_get`, `bookstack_attachment_update`, `bookstack_attachments_list`, `bookstack_book_export_get`, `bookstack_chapter_export_get`, `bookstack_export_transfer_info_get`, `bookstack_image_delete`, `bookstack_image_get`, `bookstack_image_transfer_info_get`, `bookstack_image_update`, `bookstack_images_list`, `bookstack_page_export_get`, `bookstack_shelf_create`, `bookstack_shelf_delete`, `bookstack_shelf_get`, `bookstack_shelf_update`, `bookstack_shelves_list`
- **forgejo** (28): `forgejo_actions_job_log_get`, `forgejo_actions_job_rerun`, `forgejo_issue_label_add`, `forgejo_issue_label_remove`, `forgejo_issue_labels_list`, `forgejo_issue_labels_replace`, `forgejo_label_create`, `forgejo_label_delete`, `forgejo_label_update`, `forgejo_labels_list`, `forgejo_milestone_create`, `forgejo_milestone_delete`, `forgejo_milestone_get`, `forgejo_milestone_update`, `forgejo_milestones_list`, `forgejo_pull_create`, `forgejo_pull_diff_get`, `forgejo_pull_files_list`, `forgejo_pull_get`, `forgejo_pull_merge`, `forgejo_pull_review_create`, `forgejo_pull_reviews_list`, `forgejo_pull_update`, `forgejo_pulls_list`, `forgejo_release_create`, `forgejo_release_delete`, `forgejo_release_transfer_info_get`, `forgejo_release_update`
- **immich** (9): `immich_asset_preview_get`, `immich_asset_transfer_info_get`, `immich_original_transfer_info_get`, `immich_person_merge`, `immich_person_update`, `immich_shared_link_create`, `immich_shared_link_delete`, `immich_shared_links_list`, `immich_thumbnail_transfer_info_get`
- **kaneo** (10): `kaneo_comment_create`, `kaneo_comment_delete`, `kaneo_comment_update`, `kaneo_comments_list`, `kaneo_label_create`, `kaneo_label_delete`, `kaneo_label_update`, `kaneo_labels_list`, `kaneo_task_label_assign`, `kaneo_task_label_remove`
- **linkding** (9): `linkding_asset_transfer_info_get`, `linkding_bookmark_asset_delete`, `linkding_bookmark_asset_get`, `linkding_bookmark_assets_list`, `linkding_bundle_create`, `linkding_bundle_delete`, `linkding_bundle_get`, `linkding_bundle_update`, `linkding_bundles_list`
- **mastodon** (10): `mastodon_account_follow`, `mastodon_account_get`, `mastodon_account_statuses_list`, `mastodon_account_unfollow`, `mastodon_accounts_search`, `mastodon_media_transfer_info_get`, `mastodon_notification_dismiss`, `mastodon_notifications_list`, `mastodon_relationships_list`, `mastodon_status_context_get`
- **outline** (18): `outline_attachment_transfer_info_get`, `outline_comment_create`, `outline_comment_delete`, `outline_comment_update`, `outline_comments_list`, `outline_document_export`, `outline_document_from_template_create`, `outline_document_move`, `outline_document_restore`, `outline_document_template_create`, `outline_export_transfer_info_get`, `outline_import_transfer_info_get`, `outline_revision_get`, `outline_revisions_list`, `outline_share_create`, `outline_share_revoke`, `outline_shares_list`, `outline_templates_list`
- **oxicloud** (6): `oxicloud_share_create`, `oxicloud_share_delete`, `oxicloud_shares_list`, `oxicloud_trash_empty`, `oxicloud_trash_item_restore`, `oxicloud_trash_items_list`
- **readur** (20): `readur_document_delete`, `readur_document_get`, `readur_document_label_add`, `readur_document_label_remove`, `readur_document_labels_list`, `readur_document_labels_set`, `readur_document_ocr_retry`, `readur_document_ocr_text_get`, `readur_document_retry_history_get`, `readur_document_transfer_info_get`, `readur_documents_enhanced_search`, `readur_documents_list`, `readur_documents_search`, `readur_label_create`, `readur_label_delete`, `readur_label_update`, `readur_labels_list`, `readur_ocr_languages_list`, `readur_search_facets_get`, `readur_thumbnail_transfer_info_get`
- **sure** (3): `sure_import_transfer_info_get`, `sure_imports_list`, `sure_transfers_list`
- **tandoor** (2): `tandoor_recipe_image_transfer_info_get`, `tandoor_recipe_import`

## Readur (new service)

- Knowledge domain (`/mcp/knowledge`), 20 tools (`readur_*`): documents list/search/enhanced search/get/delete, OCR text (bounded chunks), OCR retry and retry history, labels CRUD and per-document labels, OCR languages, search facets, plus two transfer info tools.
- Settings: each user stores a **personal Readur API key** (`readur_pat_...`, sent as `Authorization: Bearer`) under the `readur` service in the UI (`api_key`); `services.readur.base_url` is the server-side base URL. The credential check calls `GET /api/auth/me`.
- Transfer kinds: `readur/document` (upload and download), `readur/thumbnail` (download).

## Transfer kinds

16 kinds across the services (OxiCloud keeps its own `/mcp/pim/files/<path>` route): `outline/attachment`, `outline/import`, `outline/export`, `bookstack/image`, `bookstack/attachment`, `bookstack/export`, `linkding/asset`, `immich/asset`, `immich/original`, `immich/thumbnail`, `readur/document`, `readur/thumbnail`, `sure/import`, `tandoor/recipe_image`, `mastodon/media`, `forgejo/release_asset`. All use `GET|PUT /mcp/<domain>/transfer/<service>/<kind>`; discover them with the `<service>_<resource>_transfer_info_get` read tools; the CLI is `ilnmors-mcp-file --service ... --kind ...`. Details and limits: [tools.md](tools.md) "Transfer kinds" and [file-transfer.md](file-transfer.md).

## Not available upstream

Summarised from the per-service notes (full list in [tools.md](tools.md)): Outline nested/PDF export; BookStack page revisions; Immich `deviceAssetId`/`deviceId`, upload `albumId`, thumbnail `format`; Linkding asset update and uploads when `LD_DISABLE_ASSET_UPLOAD=true`; Sure transfer create/update/delete, goals, imports above 10 MiB; OxiCloud file versions; Forgejo release-asset download as a transfer kind; Readur document update, replace-by-reupload, server-side OCR chunking. These upstream facts come from the workers' checks of the deployed versions; the code only confirms that no such tool exists.

## Discovery and guides

- English/Korean search aliases were extended (attachment, move, comment, share, template, revision, shelf, upload, media, notification, follow, pull request/PR, label, milestone, release, bundle, trash, OCR text, ...).
- The domain guides in the initialize result now say that any service may offer transfers: discover `<service>_<resource>_transfer_info_get`; never send base64. Compact mode is unchanged: each domain still advertises only `tools_search`, `service_read`, `service_write` and `mcp_health_check` (initial tools/list 2846/2896/2846/2835 chars for pim/knowledge/home/ops, identical to HEAD; knowledge is 2953 when Readur is configured, because the tool descriptions then name Readur as an enabled service).

## Deployment notes

- New service `readur`: add `services.readur.base_url`. It must point to the **app host port 8011**, for example `http://host.containers.internal:8011` (the example config is updated; the old placeholder port 8000 is wrong for this deployment). Users add their personal Readur API key in the web UI.
- Optional `transfer_max_bytes` per service (`oxicloud`, `linkding`, `immich`, `mastodon`) overrides the raw-upload limit; other kinds have fixed limits (see tools.md).
- Linkding: set `LD_DISABLE_ASSET_UPLOAD=false` for asset uploads to work.
- The transfer routes live on the internal listener only. Clients and saved prompts that use old tool names must be updated; there are no aliases.
- `config.example.yaml` is the only new configuration reference; no database migration.
