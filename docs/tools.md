# Tool catalog (0.4.2)

Generated from registered MCP tools/list schemas with all services configured. Registration does not mean live deployment or complete upstream API coverage. API-key scopes may hide tools. All ops tools require an administrator.

## /mcp/pim

| Tool | Access | Behavior | Arguments |
| --- | --- | --- | --- |
| `oxicloud_events_list` | read | List OxiCloud CalDAV events for the logged-in user between YYYY-MM-DD dates (default: today + 7 days). | `start_date`, `end_date`, `calendar_path` |
| `oxicloud_contacts_search` | read | Search OxiCloud CardDAV contacts for the logged-in user by name, email, phone, or org. | `query` (required), `addressbook_path` |
| `oxicloud_files_list` | read | List files and folders in the logged-in user's OxiCloud WebDAV drive (read-only). | `path` |
| `oxicloud_file_text_read` | read | Read one bounded UTF-8 text page; continue from `next_offset` (bytes) until `has_more` is false. | `path` (required), `limit_chars`, `offset` |
| `oxicloud_file_bytes_read` | read | Download one bounded binary chunk (base64) from the WebDAV drive; continue from `next_offset`. | `path` (required), `offset`, `length` |
| `oxicloud_files_search` | read | Search file and folder names under an explicit, bounded WebDAV scope (Depth: 1 walk). | `query` (required), `path`, `max_depth`, `max_directories`, `limit`, `offset` |
| `oxicloud_calendars_list` | read | List the logged-in user's CalDAV calendar collections with usable collection paths. | none |
| `oxicloud_events_find` | read | Find CalDAV events with resource paths and ETags for later update or delete. | `calendar_path`, `uid`, `start_date`, `end_date`, `limit` |
| `oxicloud_event_get` | read | Read a raw iCalendar event and its ETag from the logged-in user's CalDAV calendars. | `resource_path` (required) |
| `oxicloud_addressbooks_list` | read | List the logged-in user's CardDAV address books with usable collection paths. | none |
| `oxicloud_contacts_find` | read | Find CardDAV contacts with resource paths and ETags for later update or delete. | `addressbook_path`, `query`, `limit` |
| `oxicloud_contact_get` | read | Read a raw vCard contact and its ETag from the logged-in user's CardDAV address books. | `resource_path` (required) |
| `oxicloud_contacts_list` | read | List full CardDAV contacts with resource IDs, paths and ETags; filter by contact group (category). | `addressbook_path`, `group`, `category`, `query`, `limit`, `offset` |
| `oxicloud_contact_groups_list` | read | List OxiCloud contact groups (categories) per address book with their group IDs. | `addressbook_path`, `limit`, `offset` |
| `oxicloud_file_stat_get` | read | Get size, content type, modification time and ETag for a WebDAV file (read-only). | `path` (required) |
| `oxicloud_event_create` | write | Create a CalDAV event with If-None-Match: * and return its UID-based path. resource_name selects the initial PUT URL; OxiCloud subsequently addresses the stored event by its body UID, so the returned path may differ. | `calendar_path` (required), `summary` (required), `start` (required), `end`, `description`, `location`, `uid`, `resource_name` |
| `oxicloud_event_update` | write | Update event fields in place, preserving unmanaged iCalendar properties; sends If-Match when etag is given. | `resource_path` (required), `summary`, `start`, `end`, `description`, `location`, `etag` |
| `oxicloud_event_delete` | write | Delete a CalDAV event, sending If-Match when an ETag is supplied. | `resource_path` (required), `etag` |
| `oxicloud_contact_create` | write | Create a CardDAV contact with If-None-Match: * and return its UID-based path. resource_name selects the initial PUT URL; OxiCloud subsequently addresses the stored contact by its body UID, so the returned path may differ. | `addressbook_path` (required), `name` (required), `email`, `phone`, `org`, `note`, `uid`, `resource_name` |
| `oxicloud_contact_update` | write | Update contact fields in place, preserving unmanaged vCard properties; sends If-Match when etag is given. | `resource_path` (required), `name`, `email`, `phone`, `org`, `note`, `etag` |
| `oxicloud_contact_delete` | write | Delete a CardDAV contact, sending If-Match when an ETag is supplied. | `resource_path` (required), `etag` |
| `oxicloud_file_bytes_create` | write | Create a binary file from strict base64 with If-None-Match: *; never overwrite. Payload bytes must fit the configured webdav_max_bytes limit. mime_type is a plain type/subtype. | `path` (required), `content_base64` (required), `mime_type` |
| `oxicloud_file_bytes_update` | write | Replace a binary file from strict base64 using a required strong quoted ETag. Sends If-Match, refusing a changed resource. Payload bytes must fit the configured webdav_max_bytes limit; mime_type is a plain type/subtype. | `path` (required), `content_base64` (required), `etag` (required), `mime_type` |
| `oxicloud_file_text_create` | write | Create a UTF-8 text file under the WebDAV root with If-None-Match: * (never overwrites). | `path` (required), `content` (required) |
| `oxicloud_file_text_update` | write | Replace a UTF-8 text file, sending If-Match when an ETag is supplied. | `path` (required), `content` (required), `etag` |
| `oxicloud_file_delete` | write | Delete a WebDAV file, sending If-Match when an ETag is supplied. | `path` (required), `etag` |
| `oxicloud_calendar_create` | write | Create a CalDAV calendar with MKCALENDAR inside the user's calendar home (never overwrites). | `collection_path` (required), `display_name` |
| `oxicloud_calendar_rename` | write | Set a CalDAV calendar display name with PROPPATCH (metadata only; the URL path is unchanged). | `collection_path` (required), `display_name` (required) |
| `oxicloud_calendar_delete` | write | Delete a CalDAV calendar collection and everything in it (the calendar home itself is protected). | `collection_path` (required) |
| `oxicloud_addressbook_create` | write | Create a CardDAV address book with an extended MKCOL (never overwrites). | `collection_path` (required), `display_name` |
| `oxicloud_addressbook_rename` | write | Set a CardDAV address book display name with PROPPATCH (metadata only; the URL path is unchanged). | `collection_path` (required), `display_name` (required) |
| `oxicloud_addressbook_delete` | write | Delete a CardDAV address book and its contacts (the address book home itself is protected). | `collection_path` (required) |
| `oxicloud_folder_create` | write | Create a WebDAV folder with MKCOL under the user's drive root (never overwrites). | `path` (required) |
| `oxicloud_folder_delete` | write | Delete a WebDAV folder and its contents recursively (the drive root itself is protected). | `path` (required) |
| `oxicloud_move` | write | Move or rename a WebDAV file/folder with MOVE; Destination stays on the configured origin and root. | `source_path` (required), `destination_path` (required), `overwrite` |
| `oxicloud_copy` | write | Copy a WebDAV file/folder with COPY; Destination stays on the configured origin and root. | `source_path` (required), `destination_path` (required), `overwrite` |
| `oxicloud_shares_list` | read | List the logged-in user's OxiCloud share links with their URLs (read-only). Uses ``GET /api/shares`` (page/per_page paging). Pass item_id together with item_type ("file" or "folder") to list only the shares of one item; that upstream variant is unpaged and returns every share of the item. | `item_id`, `item_type`, `limit`, `page` |
| `oxicloud_share_create` | write | Create an OxiCloud share link for a file or folder and return its public URL. item_type is "file" or "folder"; item_id is the resource UUID. password, expires_at (RFC 3339 datetime or epoch seconds) and max_downloads (positive integer, 0 = unlimited) are optional. | `item_id` (required), `item_type` (required), `item_name`, `password`, `expires_at`, `max_downloads` |
| `oxicloud_share_delete` | write | Revoke an OxiCloud share link by its share ID; the underlying file or folder is kept. | `share_id` (required) |
| `oxicloud_trash_items_list` | read | List the logged-in user's OxiCloud trashed files and folders (cursor-paged, read-only). Uses ``GET /api/trash/resources``. Follow ``next_cursor`` until ``has_more`` is false; pass the opaque ``cursor`` back unchanged and keep ``order_by`` and ``reverse`` stable across pages (upstream refuses a cursor whose sort changed). order_by is one of expires_at (default), trashed_at, name, type, size; resource_types filters ("file", "folder" or "file,folder"). | `limit`, `cursor`, `order_by`, `resource_types`, `reverse` |
| `oxicloud_trash_item_restore` | write | Restore one OxiCloud trashed item to its original location by its trash/resource id. | `trash_id` (required) |
| `oxicloud_trash_empty` | write | Permanently empty the logged-in user's OxiCloud trash (destroys every trashed item; irreversible). | none |
| `oxicloud_file_transfer_info_get` | read | Get authenticated raw upload/download endpoints for a file. Clients transfer bytes outside model context; never paste file base64 into a chat. Open WebUI attachments need the companion file-transfer toolkit. | `path` (required) |
| `kaneo_workspaces_list` | read | List Kaneo workspaces visible to the logged-in user (bounded local page; no backend paging). | `offset`, `limit` |
| `kaneo_projects_list` | read | List Kaneo projects visible to the logged-in user (bounded local page; no backend paging). | `workspace_id`, `offset`, `limit` |
| `kaneo_board_columns_list` | read | Discover this project's real board columns and reserved planned/archived statuses before filtering tasks. | `project_id` (required) |
| `kaneo_tasks_list` | read | Page through project tasks; status accepts a discovered column ID/name/slug. Reuse the same project/filter with next_cursor. | `project_id` (required), `status`, `limit`, `offset`, `cursor` |
| `kaneo_task_get` | read | Get details for a single Kaneo task visible to the logged-in user (read-only). | `task_id` (required) |
| `kaneo_project_create` | write | Create a Kaneo project in a workspace and return its ID and slug. | `name` (required), `slug`, `workspace_id`, `icon` |
| `kaneo_project_update` | write | Update project fields, merging them over the current project before a full PUT. | `project_id` (required), `name`, `slug`, `icon`, `description`, `is_public` |
| `kaneo_project_delete` | write | Permanently delete a Kaneo project and everything in it. | `project_id` (required) |
| `kaneo_task_create` | write | Create a Kaneo task in a project and return its ID, status and assignee. | `project_id` (required), `title` (required), `description`, `status`, `priority`, `due_date`, `assignee_id` |
| `kaneo_task_update` | write | Update selected task fields with a partial PATCH; omitted fields are preserved. | `task_id` (required), `title`, `description`, `priority` |
| `kaneo_task_move` | write | Move a task to a column in the same project, or to another project with the move endpoint. | `task_id` (required), `status`, `project_id` |
| `kaneo_task_assign` | write | Assign a task to a workspace member, or unassign it when assignee_id is empty. | `task_id` (required), `assignee_id` |
| `kaneo_task_due_date_set` | write | Set a task due date, or clear it when due_date is empty. | `task_id` (required), `due_date` |
| `kaneo_task_delete` | write | Permanently delete a Kaneo task and its comments, labels and time entries. | `task_id` (required) |
| `kaneo_comments_list` | read | List a Kaneo task's comments, oldest first, with author names (bounded local page; no backend paging). | `task_id` (required), `offset`, `limit` |
| `kaneo_comment_create` | write | Add a comment to a Kaneo task (max 10000 characters) and return its ID. | `task_id` (required), `content` (required) |
| `kaneo_comment_update` | write | Edit a Kaneo comment's content; only the comment's author may edit it. | `comment_id` (required), `content` (required) |
| `kaneo_comment_delete` | write | Delete a Kaneo comment; only the comment's author may delete it. | `comment_id` (required) |
| `kaneo_labels_list` | read | List a workspace's Kaneo labels with their optional task attachment (bounded local page; no backend paging). | `workspace_id`, `offset`, `limit` |
| `kaneo_label_create` | write | Create a Kaneo label in a workspace (name and color required), optionally attached to one task. | `name` (required), `color` (required), `workspace_id`, `task_id` |
| `kaneo_label_update` | write | Update a label's name and/or color, merging them over the current label before a full PUT. | `label_id` (required), `name`, `color` |
| `kaneo_label_delete` | write | Delete a Kaneo label; a large workspace cascade may need the same request repeated (pending_deletion). | `label_id` (required) |
| `kaneo_task_label_assign` | write | Attach an existing Kaneo label to a task; both must belong to the same workspace. | `label_id` (required), `task_id` (required) |
| `kaneo_task_label_remove` | write | Detach a Kaneo label from the task it is currently attached to. | `label_id` (required) |
| `mcp_health_check` | read | Check configured services accessible to this API key; report status and latency, never data or secrets. | none |

## /mcp/knowledge

| Tool | Access | Behavior | Arguments |
| --- | --- | --- | --- |
| `outline_collections_list` | read | List Outline wiki collections visible to the logged-in user (read-only). | none |
| `outline_collection_get` | read | Read one Outline collection visible to the logged-in user (read-only). | `collection_id` (required) |
| `outline_documents_list` | read | List Outline documents, optionally within one collection or under a parent document (read-only). | `collection_id`, `parent_document_id`, `limit`, `offset` |
| `outline_documents_search` | read | Search Outline documents; collection_id scopes a collection, document_id scopes a document subtree (read-only). | `query` (required), `collection_id`, `document_id`, `limit`, `offset` |
| `outline_document_get` | read | Fetch an Outline document's Markdown content visible to the logged-in user (read-only). | `document_id` (required) |
| `outline_collection_create` | write | Create an Outline collection owned by the logged-in user. permission: read\|read_write. | `name` (required), `description`, `permission`, `sharing` |
| `outline_collection_update` | write | Update an Outline collection; omitted fields are unchanged, description="" clears it. | `collection_id` (required), `name`, `description`, `permission`, `sharing` |
| `outline_collection_delete` | write | Delete an Outline collection owned by the logged-in user (destructive). | `collection_id` (required) |
| `outline_document_create` | write | Create an Outline document. publish=true requires collection_id or parent_document_id. | `title` (required), `text`, `collection_id`, `parent_document_id`, `publish` |
| `outline_document_update` | write | Update an Outline document's title/text/collection; text="" clears the body. | `document_id` (required), `title`, `text`, `collection_id` |
| `outline_document_archive` | write | Archive an Outline document (reversible; it can be restored in Outline). | `document_id` (required) |
| `outline_document_unpublish` | write | Unpublish an Outline document back to a draft (optionally detach it from its collection). | `document_id` (required), `detach` |
| `outline_document_delete` | write | Move an Outline document to the trash, or permanently delete it with permanent=true. | `document_id` (required), `permanent` |
| `outline_attachment_transfer_info_get` | read | Show the raw-byte route to upload a file as an Outline attachment (returns attachment id, url and a Markdown snippet). Never send bytes through the model. | none |
| `outline_import_transfer_info_get` | read | Show the raw-byte route to import a .md/.txt/.html/.docx file as a new Outline document. Never send bytes through the model. | none |
| `outline_export_transfer_info_get` | read | Show the raw-byte route to download one Outline document as a Markdown file. Never send bytes through the model. | none |
| `outline_document_move` | write | Move an Outline document to another collection or under another parent document; index sets its position. | `document_id` (required), `collection_id`, `parent_document_id`, `index` |
| `outline_document_restore` | write | Restore an archived or trashed Outline document, or with revision_id restore that earlier revision's content. | `document_id` (required), `revision_id`, `collection_id` |
| `outline_document_export` | read | Export one Outline document as Markdown text in a bounded chunk; continue with next_offset (read-only). | `document_id` (required), `offset`, `chunk_size` |
| `outline_revisions_list` | read | List an Outline document's revisions, newest first, without their text (read-only). | `document_id` (required), `limit`, `offset` |
| `outline_revision_get` | read | Read one Outline revision's Markdown text in a bounded chunk; continue with next_offset (read-only). | `revision_id` (required), `offset`, `chunk_size` |
| `outline_comments_list` | read | List Outline comments (as plain text), optionally for one document, collection or parent comment (read-only). | `document_id`, `collection_id`, `parent_comment_id`, `limit`, `offset` |
| `outline_comment_create` | write | Add a comment (Markdown text) to an Outline document, optionally as a reply to parent_comment_id. | `document_id` (required), `text` (required), `parent_comment_id` |
| `outline_comment_update` | write | Replace an Outline comment's content with new Markdown text. | `comment_id` (required), `text` (required) |
| `outline_comment_delete` | write | Delete an Outline comment (destructive). | `comment_id` (required) |
| `outline_shares_list` | read | List Outline share links visible to the logged-in user, optionally filtered by query (read-only). | `query`, `limit`, `offset` |
| `outline_share_create` | write | Create a share link for an Outline document; published=true makes the link publicly readable. | `document_id` (required), `published`, `include_child_documents` |
| `outline_share_revoke` | write | Revoke an Outline share link so it stops working (destructive). | `share_id` (required) |
| `outline_templates_list` | read | List Outline templates (separate templates API in 1.13), optionally by collection or title query (read-only). | `collection_id`, `query`, `limit`, `offset` |
| `outline_document_template_create` | write | Create an Outline template from an existing document (documents.templatize); the document is kept. | `document_id` (required), `collection_id`, `publish` |
| `outline_document_from_template_create` | write | Create an Outline document from a template. publish=true requires collection_id or parent_document_id. | `template_id` (required), `title`, `collection_id`, `parent_document_id`, `publish` |
| `bookstack_search` | read | Search BookStack books, chapters, and pages; page is the 1-based result page (read-only). | `query` (required), `count`, `page` |
| `bookstack_page_get` | read | Read a BookStack page visible to the logged-in user by numeric ID (read-only). | `page_id` (required) |
| `bookstack_pages_find` | read | Read a page by slug or by a same-origin BookStack page URL; provide exactly one of slug/url (read-only). | `slug`, `url`, `book_id` |
| `bookstack_book_tree_get` | read | Read a book's full chapter/page tree, bounded by max_pages (read-only). | `book_id` (required), `max_pages` |
| `bookstack_books_list` | read | List BookStack books visible to the logged-in user with offset/count paging (read-only). | `count`, `offset` |
| `bookstack_book_get` | read | Read a BookStack book and its top-level contents (read-only). | `book_id` (required) |
| `bookstack_chapters_list` | read | List BookStack chapters, optionally scoped to one book, with offset/count paging (read-only). | `book_id`, `count`, `offset` |
| `bookstack_chapter_get` | read | Read a BookStack chapter and its page list (read-only). | `chapter_id` (required) |
| `bookstack_pages_list` | read | List BookStack pages, optionally scoped to a book or chapter, with offset/count paging (read-only). | `book_id`, `chapter_id`, `count`, `offset` |
| `bookstack_book_create` | write | Create a BookStack book. Tags use "Name=Value" or "Name" strings. | `name` (required), `description`, `tags` |
| `bookstack_book_update` | write | Update a BookStack book; omitted fields are unchanged, description="" clears it. | `book_id` (required), `name`, `description`, `tags` |
| `bookstack_book_delete` | write | Delete a BookStack book (moves it to the recycle bin). | `book_id` (required) |
| `bookstack_chapter_create` | write | Create a BookStack chapter inside a book. | `book_id` (required), `name` (required), `description`, `priority`, `tags` |
| `bookstack_chapter_update` | write | Update a BookStack chapter; book_id moves it, description="" clears it. | `chapter_id` (required), `book_id`, `name`, `description`, `priority`, `tags` |
| `bookstack_chapter_delete` | write | Delete a BookStack chapter (moves it to the recycle bin). | `chapter_id` (required) |
| `bookstack_page_create` | write | Create a BookStack page in a book or chapter. format: markdown\|html. | `name` (required), `content` (required), `book_id`, `chapter_id`, `format`, `priority`, `tags` |
| `bookstack_page_update` | write | Update a BookStack page; book_id/chapter_id move it, content replaces the body. | `page_id` (required), `name`, `content`, `format`, `book_id`, `chapter_id`, `priority`, `tags` |
| `bookstack_page_delete` | write | Delete a BookStack page (moves it to the recycle bin). | `page_id` (required) |
| `bookstack_images_list` | read | List BookStack gallery and drawio images visible to the logged-in user, with offset/count paging (read-only). | `count`, `offset` |
| `bookstack_image_get` | read | Read a BookStack image's details, including embed content and thumbnail links (read-only). | `image_id` (required) |
| `bookstack_image_update` | write | Rename a BookStack gallery or drawio image (replacing the image file is upstream-only). | `image_id` (required), `name` (required) |
| `bookstack_image_delete` | write | Delete a BookStack gallery or drawio image (page content keeps its broken reference). | `image_id` (required) |
| `bookstack_image_transfer_info_get` | read | Return the raw-byte upload endpoint, parameters and limits for bookstack/image uploads (read-only). | none |
| `bookstack_attachments_list` | read | List BookStack attachments visible to the logged-in user, with offset/count paging (read-only). | `count`, `offset` |
| `bookstack_attachment_get` | read | Read a BookStack attachment; link attachments return their link, file attachments point at the download transfer kind (read-only). | `attachment_id` (required) |
| `bookstack_attachment_create` | write | Create a BookStack link attachment on a page. File attachments are uploaded through the bookstack/attachment transfer kind instead. | `name` (required), `uploaded_to` (required), `link` (required) |
| `bookstack_attachment_update` | write | Update a BookStack attachment; uploaded_to moves it to another page (replacing the file is upstream-only). | `attachment_id` (required), `name`, `uploaded_to`, `link` |
| `bookstack_attachment_delete` | write | Delete a BookStack attachment and its stored file. | `attachment_id` (required) |
| `bookstack_attachment_transfer_info_get` | read | Return the raw-byte endpoints, parameters and limits for bookstack/attachment upload and download (read-only). | none |
| `bookstack_shelves_list` | read | List BookStack shelves visible to the logged-in user, with offset/count paging (read-only). | `count`, `offset` |
| `bookstack_shelf_get` | read | Read a BookStack shelf with its visible book list (read-only). | `shelf_id` (required) |
| `bookstack_shelf_create` | write | Create a BookStack shelf. Tags use "Name=Value" strings; books lists book IDs added in order. | `name` (required), `description`, `tags`, `books` |
| `bookstack_shelf_update` | write | Update a BookStack shelf; books replaces the shelf's book assignment (empty list clears it). | `shelf_id` (required), `name`, `description`, `tags`, `books` |
| `bookstack_shelf_delete` | write | Delete a BookStack shelf (its books are not deleted). | `shelf_id` (required) |
| `bookstack_book_export_get` | read | Read a BookStack book's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only). | `book_id` (required), `format`, `offset` |
| `bookstack_chapter_export_get` | read | Read a BookStack chapter's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only). | `chapter_id` (required), `format`, `offset` |
| `bookstack_page_export_get` | read | Read a BookStack page's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only). | `page_id` (required), `format`, `offset` |
| `bookstack_export_transfer_info_get` | read | Return the raw-byte download endpoint, parameters and formats for bookstack/export downloads (read-only). | none |
| `linkding_bookmarks_search` | read | Search the logged-in user's bookmarks; an empty query lists bookmarks, archived=true lists the archive (read-only). | `query`, `tag`, `unread_only`, `limit`, `offset`, `archived` |
| `linkding_tags_list` | read | List the logged-in user's Linkding tags with offset/limit paging; the API has no tag text search (read-only). | `limit`, `offset` |
| `linkding_bookmark_get` | read | Read one of the logged-in user's Linkding bookmarks (read-only). | `bookmark_id` (required) |
| `linkding_bookmark_create` | write | Save a bookmark; an existing URL is updated by Linkding. Empty title/description may be scraped. | `url` (required), `title`, `description`, `notes`, `tags`, `unread`, `shared`, `is_archived` |
| `linkding_bookmark_update` | write | Patch a Linkding bookmark; omitted fields are unchanged, "" and [] clear fields/tags. | `bookmark_id` (required), `url`, `title`, `description`, `notes`, `tags`, `unread`, `shared`, `is_archived` |
| `linkding_bookmark_delete` | write | Delete one of the logged-in user's Linkding bookmarks (destructive). | `bookmark_id` (required) |
| `linkding_bundles_list` | read | List the logged-in user's Linkding bundles (saved searches) with offset/limit paging (read-only). | `limit`, `offset` |
| `linkding_bundle_get` | read | Read one of the logged-in user's Linkding bundles (saved searches) (read-only). | `bundle_id` (required) |
| `linkding_bundle_create` | write | Create a Linkding bundle: a named saved search over tags and filters. | `name` (required), `search`, `any_tags`, `all_tags`, `excluded_tags`, `filter_unread`, `filter_shared`, `order` |
| `linkding_bundle_update` | write | Patch a Linkding bundle; omitted fields are unchanged, "" clears a filter field. | `bundle_id` (required), `name`, `search`, `any_tags`, `all_tags`, `excluded_tags`, `filter_unread`, `filter_shared`, `order` |
| `linkding_bundle_delete` | write | Delete one of the logged-in user's Linkding bundles; bookmarks are unaffected (destructive). | `bundle_id` (required) |
| `linkding_bookmark_assets_list` | read | List a Linkding bookmark's assets (HTML snapshots, uploads) with offset/limit paging (read-only). | `bookmark_id` (required), `limit`, `offset` |
| `linkding_bookmark_asset_get` | read | Read one Linkding bookmark asset's metadata; download the file via linkding_asset_transfer_info_get (read-only). | `bookmark_id` (required), `asset_id` (required) |
| `linkding_bookmark_asset_delete` | write | Delete one Linkding bookmark asset file (destructive); the bookmark itself is kept. | `bookmark_id` (required), `asset_id` (required) |
| `linkding_asset_transfer_info_get` | read | Get the authenticated raw upload and download endpoints for Linkding bookmark assets; bytes never pass through model messages. | none |
| `immich_assets_search` | read | Semantic CLIP search across the logged-in user's Immich photos/videos (read-only). | `query` (required), `page`, `size` |
| `immich_albums_list` | read | List the logged-in user's Immich albums (read-only). | `page`, `size`, `search` |
| `immich_album_assets_list` | read | List assets in one album using Immich metadata search (read-only). | `album_id` (required), `size`, `cursor` |
| `immich_timeline_buckets_list` | read | List timeline buckets with optional album, person, tag, and visibility filters (read-only). | `album_id`, `person_id`, `tag_id`, `is_favorite`, `visibility`, `order`, `order_by`, `with_partners`, `limit`, `offset` |
| `immich_timeline_bucket_get` | read | List assets for a timeline bucket (read-only). | `time_bucket` (required), `album_id`, `person_id`, `tag_id`, `is_favorite`, `visibility`, `order`, `order_by`, `with_partners`, `limit`, `offset` |
| `immich_people_list` | read | List recognized people in the logged-in user's library (read-only). | `page`, `size`, `name`, `is_favorite`, `is_hidden`, `with_hidden` |
| `immich_person_get` | read | Read one recognized person (read-only). | `person_id` (required) |
| `immich_tags_list` | read | List tags in the logged-in user's library (read-only). | `limit`, `offset` |
| `immich_tag_assets_list` | read | List assets assigned to a tag (read-only). | `tag_id` (required), `size`, `cursor` |
| `immich_album_get` | read | Read one of the logged-in user's Immich albums (read-only). | `album_id` (required) |
| `immich_statistics_get` | read | Return photo/video counts and storage summary for the logged-in user's Immich library (read-only). | none |
| `immich_album_create` | write | Create an Immich album, optionally with up to 100 initial asset IDs. | `album_name` (required), `description`, `asset_ids` |
| `immich_album_update` | write | Update an Immich album; clear_description=true sends null, order: asc\|desc. | `album_id` (required), `album_name`, `description`, `clear_description`, `is_activity_enabled`, `order` |
| `immich_album_delete` | write | Delete an Immich album (the assets themselves are kept). | `album_id` (required) |
| `immich_album_assets_add` | write | Add up to 100 assets to an Immich album. | `album_id` (required), `asset_ids` (required) |
| `immich_album_assets_remove` | write | Remove up to 100 assets from an Immich album (assets stay in the library). | `album_id` (required), `asset_ids` (required) |
| `immich_asset_update` | write | Update Immich asset metadata (description/favorite/rating/location/visibility/date). | `asset_id` (required), `description`, `clear_description`, `is_favorite`, `rating`, `latitude`, `longitude`, `visibility`, `date_time_original` |
| `immich_asset_trash` | write | Move up to 100 Immich assets to the trash (recoverable, no permanent purge). | `asset_ids` (required) |
| `immich_person_update` | write | Update an Immich person (name, birth date, hidden); clear_birth_date=true sends null. | `person_id` (required), `name`, `birth_date`, `clear_birth_date`, `is_hidden` |
| `immich_person_merge` | write | Merge up to 100 other Immich people into person_id (their faces move there; sources are removed). | `person_id` (required), `merge_ids` (required) |
| `immich_shared_links_list` | read | List the logged-in user's Immich shared links (read-only). | `limit`, `offset`, `album_id` |
| `immich_shared_link_create` | write | Create an Immich shared link: link_type=album needs album_id; link_type=individual needs asset_ids. | `link_type` (required), `album_id`, `asset_ids`, `description`, `expires_at`, `password`, `allow_download`, `allow_upload` |
| `immich_shared_link_delete` | write | Delete an Immich shared link (the album and assets stay). | `link_id` (required) |
| `immich_asset_preview_get` | read | Return ONE small Immich thumbnail as image content so a model can look at the photo; size-capped at 300 KB (larger sizes use the immich/thumbnail transfer download). | `asset_id` (required), `size` |
| `immich_asset_transfer_info_get` | read | Get the authenticated raw upload endpoint and required params for Immich assets; file bytes never pass through model messages. | none |
| `immich_original_transfer_info_get` | read | Get the authenticated raw download endpoint for an Immich asset's original file; bytes stream outside model messages. | none |
| `immich_thumbnail_transfer_info_get` | read | Get the authenticated raw download endpoint for an Immich asset thumbnail; bytes stream outside model messages. | none |
| `readur_documents_list` | read | List the logged-in user's Readur documents with filters and paging (read-only). | `ocr_status`, `mime_types`, `label_ids`, `tags`, `sort_by`, `sort_order`, `limit`, `offset` |
| `readur_documents_search` | read | Search the user's Readur documents in simple mode (no snippets, newest first) (read-only). | `query`, `tags`, `mime_types`, `label_ids`, `ocr_status`, `sort_by`, `sort_order`, `limit`, `offset` |
| `readur_documents_enhanced_search` | read | Search Readur documents with a mode (simple\|phrase\|boolean\|fuzzy), relevance rank and snippets (read-only). | `query`, `search_mode`, `include_snippets`, `snippet_length`, `tags`, `mime_types`, `label_ids`, `ocr_status`, `sort_by`, `sort_order`, `limit`, `offset` |
| `readur_search_facets_get` | read | List the user's Readur MIME types and label names with document counts, for building filters (read-only). | none |
| `readur_document_get` | read | Read one Readur document's metadata (file, OCR status, labels), not its text (read-only). | `document_id` (required) |
| `readur_document_delete` | write | Delete one Readur document and its stored file (destructive). | `document_id` (required) |
| `readur_document_ocr_text_get` | read | Read one Readur document's extracted OCR text in a bounded chunk; continue with next_offset (read-only). | `document_id` (required), `offset`, `chunk_size` |
| `readur_document_ocr_retry` | write | Queue a Readur OCR run again for one document, optionally with another OCR language code. | `document_id` (required), `language` |
| `readur_document_retry_history_get` | read | List a Readur document's earlier OCR retries with reasons and timestamps (read-only). | `document_id` (required) |
| `readur_labels_list` | read | List the logged-in user's Readur labels with document counts, paged client-side (read-only). | `include_counts`, `limit`, `offset` |
| `readur_label_create` | write | Create a Readur label owned by the logged-in user; color is required as #rrggbb. | `name` (required), `color` (required), `description`, `background_color`, `icon` |
| `readur_label_update` | write | Update a Readur label; omitted fields are unchanged, description="" clears it. | `label_id` (required), `name`, `description`, `color`, `background_color`, `icon` |
| `readur_label_delete` | write | Delete a Readur label and remove it from every document (destructive). | `label_id` (required) |
| `readur_document_labels_list` | read | List the labels attached to one Readur document (read-only). | `document_id` (required) |
| `readur_document_labels_set` | write | Replace a Readur document's labels; labels not listed are removed and [] clears them (destructive). | `document_id` (required), `label_ids` (required) |
| `readur_document_label_add` | write | Attach one existing Readur label to a document. | `document_id` (required), `label_id` (required) |
| `readur_document_label_remove` | write | Remove one Readur label from a document (the label itself is kept). | `document_id` (required), `label_id` (required) |
| `readur_ocr_languages_list` | read | List the Readur server's available OCR languages and the user's current one, paged client-side (read-only). | `limit`, `offset` |
| `readur_document_transfer_info_get` | read | Show the raw-byte route to upload a Readur document (multipart, OCR language and labels optional) and download its original file. Never send bytes through the model. | none |
| `readur_thumbnail_transfer_info_get` | read | Show the raw-byte route to download a Readur document thumbnail image. Never send bytes through the model. | none |
| `mcp_health_check` | read | Check configured services accessible to this API key; report status and latency, never data or secrets. | none |

## /mcp/home

| Tool | Access | Behavior | Arguments |
| --- | --- | --- | --- |
| `sure_accounts_summary_get` | read | Return financial accounts and balances visible to the logged-in user from Sure (strictly read-only). In REST mode ``page``/``limit`` are sent to Sure's paginated accounts endpoint (``limit`` <= 100) and the response keeps Sure's ``pagination`` block plus a computed ``next_page``. MCP mode calls ``get_accounts`` with native ``page``/``page_size`` pagination. | `page`, `limit` |
| `sure_account_balances_list` | read | List Sure account balance snapshots (balance history) for the logged-in user (read-only). Uses the official ``GET /api/v1/balances`` endpoint of Sure 0.7.6-hotfix.2 with optional ``account_id`` (UUID), ``start_date``/``end_date`` (YYYY-MM-DD) and ``currency`` filters. Returns one page plus Sure's totals and the next page number, or explicit zero-result metadata. | `account_id`, `start_date`, `end_date`, `currency`, `page`, `limit` |
| `sure_balance_get` | read | Get one Sure balance snapshot by UUID for the logged-in user (read-only). | `balance_id` (required) |
| `sure_budgets_list` | read | List Sure budgets visible to the logged-in user (read-only). Uses the official ``GET /api/v1/budgets`` endpoint of Sure 0.7.6-hotfix.2 (``start_date``/``end_date`` filter the budget period). Sure 0.7.6-hotfix.2 does not expose a goals API, so there is no goal read tool. | `start_date`, `end_date`, `page`, `limit` |
| `sure_budget_get` | read | Get one Sure budget by UUID for the logged-in user (read-only). | `budget_id` (required) |
| `sure_transactions_query` | read | Query Sure transactions visible to the logged-in user by date range, category, or merchant (read-only). In REST mode the official paginated endpoint is used: ``page``/``limit`` (limit <= 100), plus the native ``account_id`` and ``nature`` (``income``/``expense``) filters. The response keeps Sure's ``pagination`` block and gains a computed ``next_page``. MCP mode calls ``get_transactions`` with native ``page``/``page_size`` pagination. In REST mode ``category`` is an exact category ID, sent as ``category_id``. | `start_date`, `end_date`, `category`, `search`, `limit`, `page`, `account_id`, `nature` |
| `sure_account_get` | read | Get one Sure account visible to the logged-in user by UUID. | `account_id` (required) |
| `sure_categories_list` | read | List Sure transaction categories visible to the logged-in user (paginated, read-only). Uses ``GET /api/v1/categories`` with ``page``/``limit`` (<= 100); the response keeps Sure's ``pagination`` block plus a computed ``next_page``. | `limit`, `page` |
| `sure_category_get` | read | Get one Sure category visible to the logged-in user by UUID. | `category_id` (required) |
| `sure_category_create` | write | Create a Sure category for the logged-in user (REST write). | `name` (required), `color`, `icon`, `parent_id` |
| `sure_transaction_get` | read | Get one Sure transaction visible to the logged-in user by UUID. | `transaction_id` (required) |
| `sure_transaction_create` | write | Create a Sure transaction for the logged-in user (REST write). | `account_id` (required), `date` (required), `amount` (required), `name` (required), `nature`, `category_id`, `merchant_id`, `notes`, `currency` |
| `sure_transaction_update` | write | Update fields of a Sure transaction for the logged-in user (REST write). | `transaction_id` (required), `name`, `date`, `amount`, `nature`, `category_id`, `merchant_id`, `notes` |
| `sure_transaction_delete` | write | Delete a Sure transaction for the logged-in user (REST write). | `transaction_id` (required) |
| `sure_transfers_list` | read | List Sure transfers (linked outflow/inflow transaction pairs) for the logged-in user (read-only). Uses the official ``GET /api/v1/transfers`` endpoint of Sure 0.7.6-hotfix.2 with the native ``status`` (e.g. ``pending``/``completed``), ``account_id`` (UUID), and ``start_date``/``end_date`` (ISO 8601 date) filters. Returns one page plus Sure's totals and the next page number. Sure's REST API has no transfer-creation endpoint, so transfers cannot be created here. | `status`, `account_id`, `start_date`, `end_date`, `page`, `limit` |
| `sure_imports_list` | read | List Sure imports (CSV/NDJSON imports and their statuses) for the logged-in user (read-only). Uses the official ``GET /api/v1/imports`` endpoint of Sure 0.7.6-hotfix.2 with the native ``status`` and ``type`` (e.g. ``TransactionImport``) filters. Sure answers with a ``data`` array plus a ``meta`` block; this is normalised to the shared envelope (``imports``, ``page``, ``total_count``, ``next_page``). File uploads go through the sure/import transfer kind instead. | `status`, `type`, `page`, `limit` |
| `sure_import_transfer_info_get` | read | Return the raw-byte upload endpoint, parameters and limits for sure/import uploads (read-only). Clients stream CSV (TransactionImport) or NDJSON (SureImport) files to ``POST /api/v1/imports`` outside model context through the transfer route; never paste a whole import file into a chat. | none |
| `tandoor_recipes_search` | read | Search Tandoor recipes visible to the logged-in user by name, ingredient, or keyword (read-only). | `query`, `limit`, `page` |
| `tandoor_recipe_get` | read | Get ingredients and steps for a Tandoor recipe visible to the logged-in user (read-only). | `recipe_id` (required) |
| `tandoor_foods_search` | read | Find Tandoor foods visible to the logged-in user by name (read-only). Use the returned exact names as recipe ingredient "food" values; Tandoor matches an existing food with that name or creates it when the user may do so. | `query`, `limit`, `page` |
| `tandoor_units_search` | read | Find Tandoor units visible to the logged-in user by name (read-only). Use the returned exact names as recipe ingredient "unit" values. | `query`, `limit`, `page` |
| `tandoor_mealplans_list` | read | List Tandoor meal plan entries visible to the logged-in user (default: today + 7 days, read-only). | `from_date`, `to_date`, `limit`, `page` |
| `tandoor_shopping_entries_list` | read | Read a shopping page. checked filters this page only; total is unfiltered. Continue with next_page even when no items match. Use checked=null for all states. | `checked`, `limit`, `page` |
| `tandoor_mealplan_shopping_entries_list` | read | Read existing shopping entries linked to one meal plan using the native filter. This does not generate or aggregate ingredients. checked filters this page only; total is before that filter, so continue with next_page even after zero matches. | `mealplan_id` (required), `checked`, `limit`, `page` |
| `tandoor_mealplan_get` | read | Get one Tandoor meal plan entry visible to the logged-in user (read-only). | `mealplan_id` (required) |
| `tandoor_shopping_entry_get` | read | Get one Tandoor shopping list entry for the logged-in user (read-only). | `entry_id` (required) |
| `tandoor_recipe_create` | write | Create a Tandoor recipe for the logged-in user (write). Steps can be plain instruction strings (``steps``) or structured steps with ingredients (``structured_steps``); provide only one of the two. Ingredient food/unit values are exact names, discoverable with tandoor_foods_search and tandoor_units_search; Tandoor matches or creates them by name. | `name` (required), `description`, `servings`, `working_time`, `waiting_time`, `steps`, `structured_steps` |
| `tandoor_recipe_update` | write | Update a Tandoor recipe for the logged-in user (write). ``steps`` replaces all steps with plain instructions; ``structured_steps`` replaces the step list with steps and ingredients. Provide only one of the two. Existing step/ingredient ids (from tandoor_recipe_get) are updated in place and must belong to this recipe; omit ingredient fields to keep them, use []/""/0/false to clear ingredients/note/amount/flags. | `recipe_id` (required), `name`, `description`, `servings`, `working_time`, `waiting_time`, `steps`, `structured_steps` |
| `tandoor_recipe_delete` | write | Delete a Tandoor recipe owned/visible to the logged-in user (write). | `recipe_id` (required) |
| `tandoor_recipe_import` | write | Import a recipe from a recipe website URL into Tandoor for the logged-in user (write). The deployed Tandoor scrapes the page (recipe-from-source), the parsed recipe is created, and its main image is attached when the scrape returned one. The response also lists already-existing recipes in the same space with the same source URL (duplicates); check them before importing the same site twice. | `url` (required) |
| `tandoor_mealplan_create` | write | Add a Tandoor meal plan entry for the logged-in user (write). | `from_date` (required), `meal_type_id` (required), `recipe_id`, `to_date`, `title`, `note`, `servings`, `add_to_shopping` |
| `tandoor_mealplan_update` | write | Update a Tandoor meal plan entry for the logged-in user (write). | `mealplan_id` (required), `from_date`, `to_date`, `meal_type_id`, `recipe_id`, `title`, `note`, `servings` |
| `tandoor_mealplan_delete` | write | Delete a Tandoor meal plan entry for the logged-in user (write). | `mealplan_id` (required) |
| `tandoor_shopping_entry_create` | write | Add an item to the logged-in user's Tandoor shopping list (write). | `food_name` (required), `amount` (required), `unit_name` |
| `tandoor_shopping_entry_update` | write | Update a Tandoor shopping entry, including its checked state (write). | `entry_id` (required), `checked`, `amount` |
| `tandoor_shopping_entry_delete` | write | Delete a Tandoor shopping list entry for the logged-in user (write). | `entry_id` (required) |
| `tandoor_recipe_image_transfer_info_get` | read | Get the authenticated raw upload/download endpoints for a Tandoor recipe image; bytes never pass through model messages. | none |
| `mastodon_search` | read | Search Mastodon statuses visible to the logged-in user (read-only). | `query` (required), `limit` |
| `mastodon_bookmarks_list` | read | Read bookmarks with opaque Link-header cursors; IDs may differ from status IDs. | `limit`, `max_id`, `since_id`, `min_id` |
| `mastodon_home_statuses_list` | read | Read the logged-in user's home timeline with older/newer pagination cursors. | `limit`, `max_id`, `since_id`, `min_id` |
| `mastodon_local_statuses_list` | read | Read public statuses from this instance only, using pagination cursors. | `limit`, `max_id`, `since_id`, `min_id` |
| `mastodon_public_statuses_list` | read | Read the public timeline visible to the user with pagination cursors. | `limit`, `max_id`, `since_id`, `min_id` |
| `mastodon_status_get` | read | Get one Mastodon status visible to the logged-in user (read-only). | `status_id` (required) |
| `mastodon_status_create` | write | Publish a Mastodon status as the logged-in user, optionally with media IDs (from the media upload) or a poll (write). | `status`, `visibility`, `spoiler_text`, `sensitive`, `idempotency_key`, `in_reply_to_id`, `language`, `media_ids`, `poll_options`, `poll_expires_in`, `poll_multiple`, `poll_hide_totals` |
| `mastodon_status_update` | write | Edit a Mastodon status owned by the logged-in user, optionally replacing its media or poll (write). | `status_id` (required), `status`, `spoiler_text`, `sensitive`, `language`, `media_ids`, `poll_options`, `poll_expires_in`, `poll_multiple`, `poll_hide_totals` |
| `mastodon_status_delete` | write | Delete a Mastodon status owned by the logged-in user (write). | `status_id` (required) |
| `mastodon_status_bookmark` | write | Bookmark or unbookmark a Mastodon status for the logged-in user (write). | `status_id` (required), `bookmarked` |
| `mastodon_status_favourite` | write | Favourite or unfavourite a Mastodon status for the logged-in user (write). | `status_id` (required), `favourited` |
| `mastodon_notifications_list` | read | Read the logged-in user's Mastodon notifications with Link-header cursors and type filters (read-only). | `limit`, `max_id`, `since_id`, `min_id`, `types`, `exclude_types`, `account_id` |
| `mastodon_notification_dismiss` | write | Dismiss (remove) a single Mastodon notification for the logged-in user (write). | `notification_id` (required) |
| `mastodon_status_context_get` | read | Read a Mastodon status's thread ancestors and descendants, bounded per side (read-only). | `status_id` (required), `limit` |
| `mastodon_account_get` | read | Look up one Mastodon account by username or user@domain address (read-only). | `acct` (required) |
| `mastodon_accounts_search` | read | Search Mastodon accounts by username or display name, with offset paging (read-only). | `query` (required), `limit`, `offset`, `resolve`, `following` |
| `mastodon_account_statuses_list` | read | Read one Mastodon account's statuses with cursor paging and filters (read-only). | `account_id` (required), `limit`, `max_id`, `since_id`, `min_id`, `only_media`, `exclude_replies`, `exclude_reblogs`, `pinned`, `tagged` |
| `mastodon_account_follow` | write | Follow a Mastodon account as the logged-in user (write). | `account_id` (required) |
| `mastodon_account_unfollow` | write | Unfollow a Mastodon account as the logged-in user (write). | `account_id` (required) |
| `mastodon_relationships_list` | read | Check the logged-in user's relationships with the given Mastodon account IDs, comma-separated (read-only). | `account_ids` (required) |
| `mastodon_media_transfer_info_get` | read | Get the authenticated raw upload endpoint and params for Mastodon media attachments; file bytes never pass through model messages. | none |
| `mcp_health_check` | read | Check configured services accessible to this API key; report status and latency, never data or secrets. | none |

## /mcp/ops

| Tool | Access | Behavior | Arguments |
| --- | --- | --- | --- |
| `forgejo_repos_list` | read | List Forgejo repositories visible to the logged-in admin user (admin-only, read-only). | `limit`, `page` |
| `forgejo_repo_get` | read | Get one Forgejo repository by owner and repo name (admin-only, read-only). | `owner` (required), `repo` (required) |
| `forgejo_repo_create` | write | Create a repository owned by the Forgejo token user (admin-only, write). | `name` (required), `description`, `private`, `auto_init`, `default_branch` |
| `forgejo_repo_update` | write | Edit a Forgejo repository's description, visibility, archive state or default branch (write). | `owner` (required), `repo` (required), `description`, `private`, `archived`, `default_branch` |
| `forgejo_repo_delete` | write | Delete a Forgejo repository (admin-only; requires repo ownership, write). | `owner` (required), `repo` (required) |
| `forgejo_issues_list` | read | List issues/PRs in a Forgejo repository (admin-only, read-only). | `owner` (required), `repo` (required), `state`, `limit`, `page` |
| `forgejo_issue_get` | read | Get one Forgejo issue/PR by index (admin-only, read-only). | `owner` (required), `repo` (required), `index` (required) |
| `forgejo_issue_create` | write | Create a Forgejo issue in a repository (admin-only, write). | `owner` (required), `repo` (required), `title` (required), `body`, `labels` |
| `forgejo_issue_update` | write | Edit or open/close a Forgejo issue (admin-only, write). | `owner` (required), `repo` (required), `index` (required), `title`, `body`, `state` |
| `forgejo_issue_delete` | write | Delete a Forgejo issue (admin-only; requires repository admin, write). | `owner` (required), `repo` (required), `index` (required) |
| `forgejo_issue_comment_create` | write | Create a comment on a Forgejo issue (admin-only, write). | `owner` (required), `repo` (required), `index` (required), `body` (required) |
| `forgejo_issue_comment_update` | write | Edit a Forgejo issue comment by comment id (admin-only, write). | `owner` (required), `repo` (required), `comment_id` (required), `body` (required) |
| `forgejo_issue_comment_delete` | write | Delete a Forgejo issue comment by comment id (admin-only, write). | `owner` (required), `repo` (required), `comment_id` (required) |
| `forgejo_file_get` | read | Read a Forgejo repository file (or list a directory) by path (admin-only, read-only). | `owner` (required), `repo` (required), `path` (required), `ref` |
| `forgejo_file_create` | write | Create a file in a Forgejo repository with base64-encoded content (admin-only, write). | `owner` (required), `repo` (required), `path` (required), `content` (required), `message` (required), `branch` |
| `forgejo_file_update` | write | Update a Forgejo file using the current blob SHA (admin-only, write). | `owner` (required), `repo` (required), `path` (required), `content` (required), `message` (required), `sha` (required), `branch` |
| `forgejo_file_delete` | write | Delete a Forgejo file using the current blob SHA (admin-only, write). | `owner` (required), `repo` (required), `path` (required), `message` (required), `sha` (required), `branch` |
| `forgejo_commits_list` | read | List recent commits in a Forgejo repository (admin-only, read-only). | `owner` (required), `repo` (required), `limit`, `page` |
| `forgejo_branches_list` | read | List repository branches and their commit metadata (admin-only). | `owner` (required), `repo` (required), `page`, `limit` |
| `forgejo_tags_list` | read | List repository tags with their commit targets (admin-only). | `owner` (required), `repo` (required), `page`, `limit` |
| `forgejo_releases_list` | read | List releases and release asset metadata; does not download assets (admin-only). | `owner` (required), `repo` (required), `page`, `limit` |
| `forgejo_tree_entries_list` | read | List a Git tree's file paths/types/blob SHAs, preserving tree truncation and paging metadata. | `owner` (required), `repo` (required), `sha` (required), `recursive`, `page`, `limit` |
| `forgejo_actions_runs_list` | read | List Actions workflow runs with status/conclusion (admin-only). | `owner` (required), `repo` (required), `page`, `limit` |
| `forgejo_actions_run_get` | read | Read one Actions run's status, conclusion and metadata (admin-only). | `owner` (required), `repo` (required), `run_id` (required) |
| `forgejo_actions_run_jobs_list` | read | List jobs and step statuses for one Actions run; does not read job logs (admin-only). | `owner` (required), `repo` (required), `run_id` (required), `page`, `limit` |
| `forgejo_pulls_list` | read | List pull requests in a Forgejo repository with state and paging metadata (admin-only, read-only). | `owner` (required), `repo` (required), `state`, `limit`, `page` |
| `forgejo_pull_get` | read | Read one Forgejo pull request: branches, labels, assignees, merge state (admin-only, read-only). | `owner` (required), `repo` (required), `index` (required) |
| `forgejo_pull_create` | write | Open a Forgejo pull request from head branch into base branch (admin-only, write). | `owner` (required), `repo` (required), `title` (required), `head` (required), `base` (required), `body`, `assignees`, `labels`, `milestone` |
| `forgejo_pull_update` | write | Edit a Forgejo pull request or open/close it; labels and assignees replace the current ones (admin-only, write). | `owner` (required), `repo` (required), `index` (required), `title`, `body`, `state`, `base`, `assignees`, `labels`, `milestone` |
| `forgejo_pull_files_list` | read | List the changed files of a Forgejo pull request with additions/deletions (admin-only, read-only). | `owner` (required), `repo` (required), `index` (required), `limit`, `page` |
| `forgejo_pull_diff_get` | read | Read a bounded chunk of a Forgejo pull request's unified diff; continue with next_offset (admin-only, read-only). | `owner` (required), `repo` (required), `index` (required), `offset`, `chunk_size` |
| `forgejo_pull_merge` | write | Merge a Forgejo pull request (admin-only, destructive: merging is final upstream; do is merge, rebase, rebase-merge, squash, fast-forward-only or manually-merged). | `owner` (required), `repo` (required), `index` (required), `do`, `merge_title_field`, `merge_message_field`, `delete_branch_after_merge`, `force_merge` |
| `forgejo_pull_reviews_list` | read | List the reviews of a Forgejo pull request with their approval state (admin-only, read-only). | `owner` (required), `repo` (required), `index` (required), `limit`, `page` |
| `forgejo_pull_review_create` | write | Review a Forgejo pull request: event APPROVED, REQUEST_CHANGES, COMMENT or PENDING with a body (admin-only, write). | `owner` (required), `repo` (required), `index` (required), `event` (required), `body`, `commit_id` |
| `forgejo_labels_list` | read | List a Forgejo repository's labels with colors and paging metadata (admin-only, read-only). | `owner` (required), `repo` (required), `limit`, `page` |
| `forgejo_label_create` | write | Create a label in a Forgejo repository; color is a six-digit hex value (admin-only, write). | `owner` (required), `repo` (required), `name` (required), `color` (required), `description`, `exclusive` |
| `forgejo_label_update` | write | Update one Forgejo repository label; omitted fields are unchanged (admin-only, write). | `owner` (required), `repo` (required), `label_id` (required), `name`, `color`, `description`, `exclusive` |
| `forgejo_label_delete` | write | Delete one Forgejo repository label and remove it from issues (admin-only, destructive). | `owner` (required), `repo` (required), `label_id` (required) |
| `forgejo_issue_labels_list` | read | List the labels currently attached to one Forgejo issue or pull request (admin-only, read-only). | `owner` (required), `repo` (required), `index` (required) |
| `forgejo_issue_label_add` | write | Attach existing labels to one Forgejo issue or pull request by label id (admin-only, write). | `owner` (required), `repo` (required), `index` (required), `labels` (required) |
| `forgejo_issue_labels_replace` | write | Replace all labels on one Forgejo issue or pull request; labels not listed are removed (admin-only, destructive). | `owner` (required), `repo` (required), `index` (required), `labels` (required) |
| `forgejo_issue_label_remove` | write | Remove one label from a Forgejo issue or pull request; the label itself is kept (admin-only, write). | `owner` (required), `repo` (required), `index` (required), `label_id` (required) |
| `forgejo_milestones_list` | read | List a Forgejo repository's milestones with state and due dates (admin-only, read-only). | `owner` (required), `repo` (required), `state`, `limit`, `page` |
| `forgejo_milestone_get` | read | Read one Forgejo milestone by id (admin-only, read-only). | `owner` (required), `repo` (required), `milestone_id` (required) |
| `forgejo_milestone_create` | write | Create a Forgejo milestone; due_on is RFC 3339 and state open or closed (admin-only, write). | `owner` (required), `repo` (required), `title` (required), `description`, `due_on`, `state` |
| `forgejo_milestone_update` | write | Update one Forgejo milestone or open/close it; omitted fields are unchanged (admin-only, write). | `owner` (required), `repo` (required), `milestone_id` (required), `title`, `description`, `due_on`, `state` |
| `forgejo_milestone_delete` | write | Delete one Forgejo milestone; issues keep their state (admin-only, destructive). | `owner` (required), `repo` (required), `milestone_id` (required) |
| `forgejo_release_create` | write | Create a Forgejo release for a tag (admin-only, write). | `owner` (required), `repo` (required), `tag_name` (required), `name`, `body`, `target_commitish`, `draft`, `prerelease` |
| `forgejo_release_update` | write | Update one Forgejo release; omitted fields are unchanged (admin-only, write). | `owner` (required), `repo` (required), `release_id` (required), `tag_name`, `name`, `body`, `target_commitish`, `draft`, `prerelease` |
| `forgejo_release_delete` | write | Delete one Forgejo release (the tag and its assets are not removed with it) (admin-only, destructive). | `owner` (required), `repo` (required), `release_id` (required) |
| `forgejo_release_transfer_info_get` | read | Show the raw-byte route to upload a Forgejo release asset. Never send file bytes through the model. | none |
| `forgejo_actions_job_log_get` | read | Read a bounded chunk of one Forgejo Actions job's log; continue with next_offset (admin-only, read-only). | `owner` (required), `repo` (required), `job_id` (required), `offset`, `chunk_size` |
| `forgejo_actions_job_rerun` | write | Rerun one Forgejo Actions job (admin-only, write: starts a fresh run consuming runner minutes). | `owner` (required), `repo` (required), `job_id` (required) |
| `prometheus_query` | read | Run a read-only instant PromQL query against Prometheus (admin-only). | `promql` (required) |
| `prometheus_alerts_list` | read | List active firing or pending Prometheus alerts (admin-only). | `state`, `alertname` |
| `prometheus_down_targets_list` | read | List scrape targets whose health is not 'up' in Prometheus (admin-only). | none |
| `prometheus_range_query` | read | Evaluate PromQL over an explicit interval (Unix seconds or timezone-qualified RFC3339); at most 1000 points per series. | `promql` (required), `start` (required), `end` (required), `step_seconds`, `limit` |
| `prometheus_labels_list` | read | Discover metric label names, optionally restricted to selectors and a time range. | `selectors`, `start`, `end`, `limit` |
| `prometheus_label_values_list` | read | Discover values for one conventional Prometheus label name (including __name__). | `label` (required), `selectors`, `start`, `end`, `limit` |
| `prometheus_series_list` | read | List matching time-series label sets; requires at least one selector. | `selectors` (required), `start`, `end`, `limit` |
| `prometheus_snapshot_create` | write | Create a TSDB snapshot (admin-only; backend --web.enable-admin-api required). | `skip_head` |
| `prometheus_series_delete` | write | Delete matching metric samples in an explicit time range (admin API required). | `selectors` (required), `start` (required), `end` (required) |
| `prometheus_tombstones_clean` | write | Physically remove samples previously marked deleted (admin API required). | none |
| `loki_errors_query` | read | Read recent error logs (admin-only; excludes private AI streams). | `host`, `unit`, `minutes`, `limit` |
| `loki_logs_query` | read | Read recent logs with an optional literal text filter; private AI streams excluded. | `host`, `unit`, `contains`, `minutes`, `limit` |
| `loki_logql_query` | read | Run LogQL over recent logs/metrics, adding mandatory private-AI-stream exclusions to EVERY selector. | `query` (required), `minutes`, `limit`, `step_seconds` |
| `loki_logs_write` | write | Append labelled log entries to Loki (admin-only; timestamps are nanosecond strings). | `labels` (required), `lines` (required), `timestamp_ns` |
| `mcp_health_check` | read | Check configured services accessible to this API key; report status and latency, never data or secrets. | none |

## Transfer kinds

Raw-byte transfers (see `file-transfer.md`) use one generic route per domain: `GET|PUT /mcp/<domain>/transfer/<service>/<kind>?<params>` (GET needs read scope, PUT write scope). Discover a kind through its `info tool`, which is a read tool that returns the endpoint, params and limits. Never send file bytes as base64 through the model. OxiCloud keeps its own `GET|PUT /mcp/pim/files/<path>` route (`oxicloud_file_transfer_info_get`).

| Kind (`service/kind`) | Domain | Method | Params | Limits | Info tool |
| --- | --- | --- | --- | --- | --- |
| `oxicloud/file` (route `/mcp/pim/files/<path>`) | pim | GET, PUT | path in the URL | upload `oxicloud.transfer_max_bytes` (default 512 MiB); single `Range`, optional `If-Match` | `oxicloud_file_transfer_info_get` |
| `outline/attachment` | knowledge | PUT | `document_id` (optional), `filename` (required) | 100 MiB | `outline_attachment_transfer_info_get` |
| `outline/import` | knowledge | PUT | `collection_id` or `parent_document_id`, `publish`, `filename` (.md, .txt, .html, .docx; required) | 100 MiB; Markdown, text, HTML, DOCX or octet-stream | `outline_import_transfer_info_get` |
| `outline/export` | knowledge | GET | `id` (document id or url id) | one document as Markdown | `outline_export_transfer_info_get` |
| `bookstack/image` | knowledge | PUT | `uploaded_to` (page id, required), `type` (gallery or drawio), `name` | 32 MiB; JPEG, PNG, GIF, WebP, AVIF | `bookstack_image_transfer_info_get` |
| `bookstack/attachment` | knowledge | PUT, GET | upload: `uploaded_to` (required), `name`; download: `id` | upload 64 MiB | `bookstack_attachment_transfer_info_get` |
| `bookstack/export` | knowledge | GET | `type` (book, chapter, page), `id`, `format` (markdown, plaintext, html, pdf, zip) | streamed | `bookstack_export_transfer_info_get` |
| `linkding/asset` | knowledge | PUT, GET | `bookmark_id` (required); download also `asset_id` | upload 512 MiB; upstream may disable uploads (`LD_DISABLE_ASSET_UPLOAD`) | `linkding_asset_transfer_info_get` |
| `immich/asset` | knowledge | PUT | `fileCreatedAt`, `fileModifiedAt` (required); optional album | 512 MiB (`immich.transfer_max_bytes`) | `immich_asset_transfer_info_get` |
| `immich/original` | knowledge | GET | `asset_id` | streamed | `immich_original_transfer_info_get` |
| `immich/thumbnail` | knowledge | GET | `asset_id` (thumbnail, preview or fullsize size) | streamed | `immich_thumbnail_transfer_info_get` |
| `readur/document` | knowledge | PUT, GET | upload: `filename`, `ocr_language`, `label_ids`; download: `id` | upload 512 MiB | `readur_document_transfer_info_get` |
| `readur/thumbnail` | knowledge | GET | `id` (document UUID) | streamed | `readur_thumbnail_transfer_info_get` |
| `sure/import` | home | PUT | `type` (TransactionImport or SureImport), `account_id`, `publish`, `columns` | 10 MiB; CSV, plain text, JSON, NDJSON | `sure_import_transfer_info_get` |
| `tandoor/recipe_image` | home | PUT, GET | `recipe_id` (required) | 32 MiB; JPEG, PNG, GIF, WebP | `tandoor_recipe_image_transfer_info_get` |
| `mastodon/media` | home | PUT | `description`, `focus` | 100 MiB (`mastodon.transfer_max_bytes`) | `mastodon_media_transfer_info_get` |
| `forgejo/release_asset` | ops | PUT | `owner`, `repo`, `release_id` (required), `name` | 512 MiB | `forgejo_release_transfer_info_get` |

## Not available upstream

Capabilities that are absent from the upstream API of the deployed version (or that upstream refuses by design), so no tool exists. Other omitted upstream endpoints were simply not requested and are not listed. Reasons come from the integration notes and were checked against the code only to the extent that the corresponding tool does not exist.

### Outline

- Nested (`includeChildDocuments`) export is an asynchronous zip file operation, and PDF export is absent from the community edition: only single-document Markdown export is exposed (`outline_document_export`, `outline/export`).

### BookStack

- Page revisions: the API has no revision endpoints (v26.09.3); revisions exist only in the web UI.

### Immich

- `deviceAssetId` / `deviceId` upload fields were removed in Immich v3; the upload kind ignores them and requires `fileCreatedAt` and `fileModifiedAt`.
- `albumId` on the upload call does not exist in v3.4.2; an optional album assignment is a second confirmed call, and a failure is reported in the upload response.
- Thumbnail `format` (jpeg/webp) does not exist in v3.4.2; the thumbnail size `original` is deprecated (use `immich/original`).

### Linkding

- Asset update (PATCH/PUT): the upstream asset viewset has list, retrieve and delete only.
- Asset upload fails with 403 when upstream sets `LD_DISABLE_ASSET_UPLOAD=true`.

### Sure

- Transfers cannot be created, updated or deleted: the REST API has only index and show; transfers arise from transaction pairing.
- Savings goals: Sure 0.7.6 has no goals API.
- Imports are limited upstream to 10 MiB; split larger files.

### OxiCloud

- File versions: OxiCloud 0.10.1 has no versions API.

### Forgejo

- Release asset download as a transfer kind: assets are served through token-authenticated `browser_download_url` redirects with no direct authenticated byte route to proxy, so only upload is registered.

### Readur

- Document title/metadata update: `/api/documents/{id}` supports only GET and DELETE in 3.1.4; labels are the only editable part.
- Replacing a document by re-uploading: upstream deduplicates by file hash and answers `duplicate`.
- Server-side OCR-text chunking: upstream returns the whole text; the tool chunks after fetching.

### Mastodon

- Clearing all notifications at once is deliberately not exposed (irreversible bulk deletion); only single dismissal.

### Kaneo and Tandoor

- No upstream gaps recorded. Tandoor image import from a URL is deliberately not offered (SSRF risk) and recipes are imported only from one URL at a time.

## Naming rule

Tool names follow `<service>_<resource>[_<qualifier>]_<action>` with the action last: plural resources for actions on many items (`list`, `search`, `find`, `query`), singular for actions on one item (`get`, `create`, `update`, `delete`, …). Names were normalised to this rule on 2026-11-30 without aliases; clients rediscover tools through `tools_search`.
