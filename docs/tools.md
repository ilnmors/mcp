# Tool catalog (0.3.0 development)

Generated from registered MCP tools/list schemas with all services configured. Registration does not mean live deployment or complete upstream API coverage. API-key scopes may hide tools. All ops tools require an administrator.

## /mcp/pim

| Tool | Access | Behavior | Arguments |
| --- | --- | --- | --- |
| `oxicloud_calendar_list` | read | List OxiCloud CalDAV events for the logged-in user between YYYY-MM-DD dates (default: today + 7 days). | `start_date`, `end_date`, `calendar_path` |
| `oxicloud_contacts_search` | read | Search OxiCloud CardDAV contacts for the logged-in user by name, email, phone, or org. | `query` (required), `addressbook_path` |
| `oxicloud_files_list` | read | List files and folders in the logged-in user's OxiCloud WebDAV drive (read-only). | `path` |
| `oxicloud_files_read_text` | read | Read one bounded UTF-8 text page; continue from `next_offset` (bytes) until `has_more` is false. | `path` (required), `limit_chars`, `offset` |
| `oxicloud_files_read_bytes` | read | Download one bounded binary chunk (base64) from the WebDAV drive; continue from `next_offset`. | `path` (required), `offset`, `length` |
| `oxicloud_files_search` | read | Search file and folder names under an explicit, bounded WebDAV scope (Depth: 1 walk). | `query` (required), `path`, `max_depth`, `max_directories`, `limit`, `offset` |
| `oxicloud_calendar_collections` | read | List the logged-in user's CalDAV calendar collections with usable collection paths. | none |
| `oxicloud_events_find` | read | Find CalDAV events with resource paths and ETags for later update or delete. | `calendar_path`, `uid`, `start_date`, `end_date`, `limit` |
| `oxicloud_event_get` | read | Read a raw iCalendar event and its ETag from the logged-in user's CalDAV calendars. | `resource_path` (required) |
| `oxicloud_addressbooks_list` | read | List the logged-in user's CardDAV address books with usable collection paths. | none |
| `oxicloud_contacts_find` | read | Find CardDAV contacts with resource paths and ETags for later update or delete. | `addressbook_path`, `query`, `limit` |
| `oxicloud_contact_get` | read | Read a raw vCard contact and its ETag from the logged-in user's CardDAV address books. | `resource_path` (required) |
| `oxicloud_contacts_list` | read | List full CardDAV contacts with resource IDs, paths and ETags; filter by contact group (category). | `addressbook_path`, `group`, `category`, `query`, `limit`, `offset` |
| `oxicloud_contact_groups` | read | List OxiCloud contact groups (categories) per address book with their group IDs. | `addressbook_path`, `limit`, `offset` |
| `oxicloud_files_stat` | read | Get size, content type, modification time and ETag for a WebDAV file (read-only). | `path` (required) |
| `oxicloud_event_create` | write | Create a CalDAV event with If-None-Match: * and return its UID-based path. resource_name selects the initial PUT URL; OxiCloud subsequently addresses the stored event by its body UID, so the returned path may differ. | `calendar_path` (required), `summary` (required), `start` (required), `end`, `description`, `location`, `uid`, `resource_name` |
| `oxicloud_event_update` | write | Update event fields in place, preserving unmanaged iCalendar properties; sends If-Match when etag is given. | `resource_path` (required), `summary`, `start`, `end`, `description`, `location`, `etag` |
| `oxicloud_event_delete` | write | Delete a CalDAV event, sending If-Match when an ETag is supplied. | `resource_path` (required), `etag` |
| `oxicloud_contact_create` | write | Create a CardDAV contact with If-None-Match: * and return its UID-based path. resource_name selects the initial PUT URL; OxiCloud subsequently addresses the stored contact by its body UID, so the returned path may differ. | `addressbook_path` (required), `name` (required), `email`, `phone`, `org`, `note`, `uid`, `resource_name` |
| `oxicloud_contact_update` | write | Update contact fields in place, preserving unmanaged vCard properties; sends If-Match when etag is given. | `resource_path` (required), `name`, `email`, `phone`, `org`, `note`, `etag` |
| `oxicloud_contact_delete` | write | Delete a CardDAV contact, sending If-Match when an ETag is supplied. | `resource_path` (required), `etag` |
| `oxicloud_file_create_bytes` | write | Create a binary file from strict base64 with If-None-Match: *; never overwrite. Payload bytes must fit the configured webdav_max_bytes limit. mime_type is a plain type/subtype. | `path` (required), `content_base64` (required), `mime_type` |
| `oxicloud_file_update_bytes` | write | Replace a binary file from strict base64 using a required strong quoted ETag. Sends If-Match, refusing a changed resource. Payload bytes must fit the configured webdav_max_bytes limit; mime_type is a plain type/subtype. | `path` (required), `content_base64` (required), `etag` (required), `mime_type` |
| `oxicloud_file_create_text` | write | Create a UTF-8 text file under the WebDAV root with If-None-Match: * (never overwrites). | `path` (required), `content` (required) |
| `oxicloud_file_update_text` | write | Replace a UTF-8 text file, sending If-Match when an ETag is supplied. | `path` (required), `content` (required), `etag` |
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
| `oxicloud_file_transfer_info` | read | Get authenticated raw upload/download endpoints for a file. Clients transfer bytes outside model context; never paste file base64 into a chat. Open WebUI attachments need the companion file-transfer toolkit. | `path` (required) |
| `kaneo_workspaces_list` | read | List Kaneo workspaces visible to the logged-in user (bounded local page; no backend paging). | `offset`, `limit` |
| `kaneo_projects_list` | read | List Kaneo projects visible to the logged-in user (bounded local page; no backend paging). | `workspace_id`, `offset`, `limit` |
| `kaneo_board_columns` | read | Discover this project's real board columns and reserved planned/archived statuses before filtering tasks. | `project_id` (required) |
| `kaneo_tasks_list` | read | Page through project tasks; status accepts a discovered column ID/name/slug. Reuse the same project/filter with next_cursor. | `project_id` (required), `status`, `limit`, `offset`, `cursor` |
| `kaneo_task_get` | read | Get details for a single Kaneo task visible to the logged-in user (read-only). | `task_id` (required) |
| `kaneo_project_create` | write | Create a Kaneo project in a workspace and return its ID and slug. | `name` (required), `slug`, `workspace_id`, `icon` |
| `kaneo_project_update` | write | Update project fields, merging them over the current project before a full PUT. | `project_id` (required), `name`, `slug`, `icon`, `description`, `is_public` |
| `kaneo_project_delete` | write | Permanently delete a Kaneo project and everything in it. | `project_id` (required) |
| `kaneo_task_create` | write | Create a Kaneo task in a project and return its ID, status and assignee. | `project_id` (required), `title` (required), `description`, `status`, `priority`, `due_date`, `assignee_id` |
| `kaneo_task_update` | write | Update selected task fields with a partial PATCH; omitted fields are preserved. | `task_id` (required), `title`, `description`, `priority` |
| `kaneo_task_move` | write | Move a task to a column in the same project, or to another project with the move endpoint. | `task_id` (required), `status`, `project_id` |
| `kaneo_task_assign` | write | Assign a task to a workspace member, or unassign it when assignee_id is empty. | `task_id` (required), `assignee_id` |
| `kaneo_task_set_due_date` | write | Set a task due date, or clear it when due_date is empty. | `task_id` (required), `due_date` |
| `kaneo_task_delete` | write | Permanently delete a Kaneo task and its comments, labels and time entries. | `task_id` (required) |
| `mcp_health_check` | read | Check configured services accessible to this API key; report status and latency, never data or secrets. | none |

## /mcp/knowledge

| Tool | Access | Behavior | Arguments |
| --- | --- | --- | --- |
| `outline_collections_list` | read | List Outline wiki collections visible to the logged-in user (read-only). | none |
| `outline_collections_get` | read | Read one Outline collection visible to the logged-in user (read-only). | `collection_id` (required) |
| `outline_documents_list` | read | List Outline documents, optionally within one collection or under a parent document (read-only). | `collection_id`, `parent_document_id`, `limit`, `offset` |
| `outline_search` | read | Search Outline documents; collection_id scopes a collection, document_id scopes a document subtree (read-only). | `query` (required), `collection_id`, `document_id`, `limit`, `offset` |
| `outline_get_document` | read | Fetch an Outline document's Markdown content visible to the logged-in user (read-only). | `document_id` (required) |
| `outline_collections_create` | write | Create an Outline collection owned by the logged-in user. permission: read\|read_write. | `name` (required), `description`, `permission`, `sharing` |
| `outline_collections_update` | write | Update an Outline collection; omitted fields are unchanged, description="" clears it. | `collection_id` (required), `name`, `description`, `permission`, `sharing` |
| `outline_collections_delete` | write | Delete an Outline collection owned by the logged-in user (destructive). | `collection_id` (required) |
| `outline_documents_create` | write | Create an Outline document. publish=true requires collection_id or parent_document_id. | `title` (required), `text`, `collection_id`, `parent_document_id`, `publish` |
| `outline_documents_update` | write | Update an Outline document's title/text/collection; text="" clears the body. | `document_id` (required), `title`, `text`, `collection_id` |
| `outline_documents_archive` | write | Archive an Outline document (reversible; it can be restored in Outline). | `document_id` (required) |
| `outline_documents_unpublish` | write | Unpublish an Outline document back to a draft (optionally detach it from its collection). | `document_id` (required), `detach` |
| `outline_documents_delete` | write | Move an Outline document to the trash, or permanently delete it with permanent=true. | `document_id` (required), `permanent` |
| `bookstack_search` | read | Search BookStack books, chapters, and pages; page is the 1-based result page (read-only). | `query` (required), `count`, `page` |
| `bookstack_get_page` | read | Read a BookStack page visible to the logged-in user by numeric ID (read-only). | `page_id` (required) |
| `bookstack_page_find` | read | Read a page by slug or by a same-origin BookStack page URL; provide exactly one of slug/url (read-only). | `slug`, `url`, `book_id` |
| `bookstack_book_tree` | read | Read a book's full chapter/page tree, bounded by max_pages (read-only). | `book_id` (required), `max_pages` |
| `bookstack_books_list` | read | List BookStack books visible to the logged-in user with offset/count paging (read-only). | `count`, `offset` |
| `bookstack_books_get` | read | Read a BookStack book and its top-level contents (read-only). | `book_id` (required) |
| `bookstack_chapters_list` | read | List BookStack chapters, optionally scoped to one book, with offset/count paging (read-only). | `book_id`, `count`, `offset` |
| `bookstack_chapters_get` | read | Read a BookStack chapter and its page list (read-only). | `chapter_id` (required) |
| `bookstack_pages_list` | read | List BookStack pages, optionally scoped to a book or chapter, with offset/count paging (read-only). | `book_id`, `chapter_id`, `count`, `offset` |
| `bookstack_books_create` | write | Create a BookStack book. Tags use "Name=Value" or "Name" strings. | `name` (required), `description`, `tags` |
| `bookstack_books_update` | write | Update a BookStack book; omitted fields are unchanged, description="" clears it. | `book_id` (required), `name`, `description`, `tags` |
| `bookstack_books_delete` | write | Delete a BookStack book (moves it to the recycle bin). | `book_id` (required) |
| `bookstack_chapters_create` | write | Create a BookStack chapter inside a book. | `book_id` (required), `name` (required), `description`, `priority`, `tags` |
| `bookstack_chapters_update` | write | Update a BookStack chapter; book_id moves it, description="" clears it. | `chapter_id` (required), `book_id`, `name`, `description`, `priority`, `tags` |
| `bookstack_chapters_delete` | write | Delete a BookStack chapter (moves it to the recycle bin). | `chapter_id` (required) |
| `bookstack_pages_create` | write | Create a BookStack page in a book or chapter. format: markdown\|html. | `name` (required), `content` (required), `book_id`, `chapter_id`, `format`, `priority`, `tags` |
| `bookstack_pages_update` | write | Update a BookStack page; book_id/chapter_id move it, content replaces the body. | `page_id` (required), `name`, `content`, `format`, `book_id`, `chapter_id`, `priority`, `tags` |
| `bookstack_pages_delete` | write | Delete a BookStack page (moves it to the recycle bin). | `page_id` (required) |
| `linkding_search` | read | Search the logged-in user's bookmarks; an empty query lists bookmarks, archived=true lists the archive (read-only). | `query`, `tag`, `unread_only`, `limit`, `offset`, `archived` |
| `linkding_tags_list` | read | List the logged-in user's Linkding tags with offset/limit paging; the API has no tag text search (read-only). | `limit`, `offset` |
| `linkding_get_bookmark` | read | Read one of the logged-in user's Linkding bookmarks (read-only). | `bookmark_id` (required) |
| `linkding_create_bookmark` | write | Save a bookmark; an existing URL is updated by Linkding. Empty title/description may be scraped. | `url` (required), `title`, `description`, `notes`, `tags`, `unread`, `shared`, `is_archived` |
| `linkding_update_bookmark` | write | Patch a Linkding bookmark; omitted fields are unchanged, "" and [] clear fields/tags. | `bookmark_id` (required), `url`, `title`, `description`, `notes`, `tags`, `unread`, `shared`, `is_archived` |
| `linkding_delete_bookmark` | write | Delete one of the logged-in user's Linkding bookmarks (destructive). | `bookmark_id` (required) |
| `immich_search_smart` | read | Semantic CLIP search across the logged-in user's Immich photos/videos (read-only). | `query` (required), `page`, `size` |
| `immich_albums_list` | read | List the logged-in user's Immich albums (read-only). | `page`, `size`, `search` |
| `immich_album_assets` | read | List assets in one album using Immich metadata search (read-only). | `album_id` (required), `size`, `cursor` |
| `immich_timeline_buckets` | read | List timeline buckets with optional album, person, tag, and visibility filters (read-only). | `album_id`, `person_id`, `tag_id`, `is_favorite`, `visibility`, `order`, `order_by`, `with_partners`, `limit`, `offset` |
| `immich_timeline_bucket` | read | List assets for a timeline bucket (read-only). | `time_bucket` (required), `album_id`, `person_id`, `tag_id`, `is_favorite`, `visibility`, `order`, `order_by`, `with_partners`, `limit`, `offset` |
| `immich_people_list` | read | List recognized people in the logged-in user's library (read-only). | `page`, `size`, `name`, `is_favorite`, `is_hidden`, `with_hidden` |
| `immich_person_get` | read | Read one recognized person (read-only). | `person_id` (required) |
| `immich_tags_list` | read | List tags in the logged-in user's library (read-only). | `limit`, `offset` |
| `immich_tag_assets` | read | List assets assigned to a tag (read-only). | `tag_id` (required), `size`, `cursor` |
| `immich_album_get` | read | Read one of the logged-in user's Immich albums (read-only). | `album_id` (required) |
| `immich_statistics` | read | Return photo/video counts and storage summary for the logged-in user's Immich library (read-only). | none |
| `immich_album_create` | write | Create an Immich album, optionally with up to 100 initial asset IDs. | `album_name` (required), `description`, `asset_ids` |
| `immich_album_update` | write | Update an Immich album; clear_description=true sends null, order: asc\|desc. | `album_id` (required), `album_name`, `description`, `clear_description`, `is_activity_enabled`, `order` |
| `immich_album_delete` | write | Delete an Immich album (the assets themselves are kept). | `album_id` (required) |
| `immich_album_add_assets` | write | Add up to 100 assets to an Immich album. | `album_id` (required), `asset_ids` (required) |
| `immich_album_remove_assets` | write | Remove up to 100 assets from an Immich album (assets stay in the library). | `album_id` (required), `asset_ids` (required) |
| `immich_asset_update` | write | Update Immich asset metadata (description/favorite/rating/location/visibility/date). | `asset_id` (required), `description`, `clear_description`, `is_favorite`, `rating`, `latitude`, `longitude`, `visibility`, `date_time_original` |
| `immich_asset_trash` | write | Move up to 100 Immich assets to the trash (recoverable, no permanent purge). | `asset_ids` (required) |
| `mcp_health_check` | read | Check configured services accessible to this API key; report status and latency, never data or secrets. | none |

## /mcp/home

| Tool | Access | Behavior | Arguments |
| --- | --- | --- | --- |
| `sure_accounts_summary` | read | Return financial accounts and balances visible to the logged-in user from Sure (strictly read-only). In REST mode ``page``/``limit`` are sent to Sure's paginated accounts endpoint (``limit`` <= 100) and the response keeps Sure's ``pagination`` block plus a computed ``next_page``. MCP mode calls ``get_accounts`` with native ``page``/``page_size`` pagination. | `page`, `limit` |
| `sure_account_balances` | read | List Sure account balance snapshots (balance history) for the logged-in user (read-only). Uses the official ``GET /api/v1/balances`` endpoint of Sure 0.7.6-hotfix.2 with optional ``account_id`` (UUID), ``start_date``/``end_date`` (YYYY-MM-DD) and ``currency`` filters. Returns one page plus Sure's totals and the next page number, or explicit zero-result metadata. | `account_id`, `start_date`, `end_date`, `currency`, `page`, `limit` |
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
| `tandoor_recipes_search` | read | Search Tandoor recipes visible to the logged-in user by name, ingredient, or keyword (read-only). | `query`, `limit`, `page` |
| `tandoor_recipe_get` | read | Get ingredients and steps for a Tandoor recipe visible to the logged-in user (read-only). | `recipe_id` (required) |
| `tandoor_food_search` | read | Find Tandoor foods visible to the logged-in user by name (read-only). Use the returned exact names as recipe ingredient "food" values; Tandoor matches an existing food with that name or creates it when the user may do so. | `query`, `limit`, `page` |
| `tandoor_unit_search` | read | Find Tandoor units visible to the logged-in user by name (read-only). Use the returned exact names as recipe ingredient "unit" values. | `query`, `limit`, `page` |
| `tandoor_mealplan_list` | read | List Tandoor meal plan entries visible to the logged-in user (default: today + 7 days, read-only). | `from_date`, `to_date`, `limit`, `page` |
| `tandoor_shopping_list` | read | Read a shopping page. checked filters this page only; total is unfiltered. Continue with next_page even when no items match. Use checked=null for all states. | `checked`, `limit`, `page` |
| `tandoor_mealplan_shopping_list` | read | Read existing shopping entries linked to one meal plan using the native filter. This does not generate or aggregate ingredients. checked filters this page only; total is before that filter, so continue with next_page even after zero matches. | `mealplan_id` (required), `checked`, `limit`, `page` |
| `tandoor_mealplan_get` | read | Get one Tandoor meal plan entry visible to the logged-in user (read-only). | `mealplan_id` (required) |
| `tandoor_shopping_entry_get` | read | Get one Tandoor shopping list entry for the logged-in user (read-only). | `entry_id` (required) |
| `tandoor_recipe_create` | write | Create a Tandoor recipe for the logged-in user (write). Steps can be plain instruction strings (``steps``) or structured steps with ingredients (``structured_steps``); provide only one of the two. Ingredient food/unit values are exact names, discoverable with tandoor_food_search and tandoor_unit_search; Tandoor matches or creates them by name. | `name` (required), `description`, `servings`, `working_time`, `waiting_time`, `steps`, `structured_steps` |
| `tandoor_recipe_update` | write | Update a Tandoor recipe for the logged-in user (write). ``steps`` replaces all steps with plain instructions; ``structured_steps`` replaces the step list with steps and ingredients. Provide only one of the two. Existing step/ingredient ids (from tandoor_recipe_get) are updated in place and must belong to this recipe; omit ingredient fields to keep them, use []/""/0/false to clear ingredients/note/amount/flags. | `recipe_id` (required), `name`, `description`, `servings`, `working_time`, `waiting_time`, `steps`, `structured_steps` |
| `tandoor_recipe_delete` | write | Delete a Tandoor recipe owned/visible to the logged-in user (write). | `recipe_id` (required) |
| `tandoor_mealplan_create` | write | Add a Tandoor meal plan entry for the logged-in user (write). | `from_date` (required), `meal_type_id` (required), `recipe_id`, `to_date`, `title`, `note`, `servings`, `add_to_shopping` |
| `tandoor_mealplan_update` | write | Update a Tandoor meal plan entry for the logged-in user (write). | `mealplan_id` (required), `from_date`, `to_date`, `meal_type_id`, `recipe_id`, `title`, `note`, `servings` |
| `tandoor_mealplan_delete` | write | Delete a Tandoor meal plan entry for the logged-in user (write). | `mealplan_id` (required) |
| `tandoor_shopping_entry_create` | write | Add an item to the logged-in user's Tandoor shopping list (write). | `food_name` (required), `amount` (required), `unit_name` |
| `tandoor_shopping_entry_update` | write | Update a Tandoor shopping entry, including its checked state (write). | `entry_id` (required), `checked`, `amount` |
| `tandoor_shopping_entry_delete` | write | Delete a Tandoor shopping list entry for the logged-in user (write). | `entry_id` (required) |
| `mastodon_search` | read | Search Mastodon statuses visible to the logged-in user (read-only). | `query` (required), `limit` |
| `mastodon_bookmarks` | read | Read bookmarks with opaque Link-header cursors; IDs may differ from status IDs. | `limit`, `max_id`, `since_id`, `min_id` |
| `mastodon_timeline_home` | read | Read the logged-in user's home timeline with older/newer pagination cursors. | `limit`, `max_id`, `since_id`, `min_id` |
| `mastodon_timeline_local` | read | Read public statuses from this instance only, using pagination cursors. | `limit`, `max_id`, `since_id`, `min_id` |
| `mastodon_timeline_public` | read | Read the public timeline visible to the user with pagination cursors. | `limit`, `max_id`, `since_id`, `min_id` |
| `mastodon_status_get` | read | Get one Mastodon status visible to the logged-in user (read-only). | `status_id` (required) |
| `mastodon_status_create` | write | Publish a Mastodon status as the logged-in user with optional visibility and Idempotency-Key (write). | `status` (required), `visibility`, `spoiler_text`, `sensitive`, `idempotency_key`, `in_reply_to_id`, `language` |
| `mastodon_status_edit` | write | Edit a Mastodon status owned by the logged-in user (write). | `status_id` (required), `status` (required), `spoiler_text`, `sensitive`, `language` |
| `mastodon_status_delete` | write | Delete a Mastodon status owned by the logged-in user (write). | `status_id` (required) |
| `mastodon_status_bookmark` | write | Bookmark or unbookmark a Mastodon status for the logged-in user (write). | `status_id` (required), `bookmarked` |
| `mastodon_status_favourite` | write | Favourite or unfavourite a Mastodon status for the logged-in user (write). | `status_id` (required), `favourited` |
| `mcp_health_check` | read | Check configured services accessible to this API key; report status and latency, never data or secrets. | none |

## /mcp/ops

| Tool | Access | Behavior | Arguments |
| --- | --- | --- | --- |
| `forgejo_repos_list` | read | List Forgejo repositories visible to the logged-in admin user (admin-only, read-only). | `limit`, `page` |
| `forgejo_repo_get` | read | Get one Forgejo repository by owner and repo name (admin-only, read-only). | `owner` (required), `repo` (required) |
| `forgejo_repo_create` | write | Create a repository owned by the Forgejo token user (admin-only, write). | `name` (required), `description`, `private`, `auto_init`, `default_branch` |
| `forgejo_repo_edit` | write | Edit a Forgejo repository's description, visibility, archive state or default branch (write). | `owner` (required), `repo` (required), `description`, `private`, `archived`, `default_branch` |
| `forgejo_repo_delete` | write | Delete a Forgejo repository (admin-only; requires repo ownership, write). | `owner` (required), `repo` (required) |
| `forgejo_issues_list` | read | List issues/PRs in a Forgejo repository (admin-only, read-only). | `owner` (required), `repo` (required), `state`, `limit`, `page` |
| `forgejo_issue_get` | read | Get one Forgejo issue/PR by index (admin-only, read-only). | `owner` (required), `repo` (required), `index` (required) |
| `forgejo_issue_create` | write | Create a Forgejo issue in a repository (admin-only, write). | `owner` (required), `repo` (required), `title` (required), `body`, `labels` |
| `forgejo_issue_edit` | write | Edit or open/close a Forgejo issue (admin-only, write). | `owner` (required), `repo` (required), `index` (required), `title`, `body`, `state` |
| `forgejo_issue_delete` | write | Delete a Forgejo issue (admin-only; requires repository admin, write). | `owner` (required), `repo` (required), `index` (required) |
| `forgejo_issue_comment_create` | write | Create a comment on a Forgejo issue (admin-only, write). | `owner` (required), `repo` (required), `index` (required), `body` (required) |
| `forgejo_issue_comment_edit` | write | Edit a Forgejo issue comment by comment id (admin-only, write). | `owner` (required), `repo` (required), `comment_id` (required), `body` (required) |
| `forgejo_issue_comment_delete` | write | Delete a Forgejo issue comment by comment id (admin-only, write). | `owner` (required), `repo` (required), `comment_id` (required) |
| `forgejo_file_get` | read | Read a Forgejo repository file (or list a directory) by path (admin-only, read-only). | `owner` (required), `repo` (required), `path` (required), `ref` |
| `forgejo_file_create` | write | Create a file in a Forgejo repository with base64-encoded content (admin-only, write). | `owner` (required), `repo` (required), `path` (required), `content` (required), `message` (required), `branch` |
| `forgejo_file_update` | write | Update a Forgejo file using the current blob SHA (admin-only, write). | `owner` (required), `repo` (required), `path` (required), `content` (required), `message` (required), `sha` (required), `branch` |
| `forgejo_file_delete` | write | Delete a Forgejo file using the current blob SHA (admin-only, write). | `owner` (required), `repo` (required), `path` (required), `message` (required), `sha` (required), `branch` |
| `forgejo_commits_recent` | read | List recent commits in a Forgejo repository (admin-only, read-only). | `owner` (required), `repo` (required), `limit`, `page` |
| `forgejo_branches_list` | read | List repository branches and their commit metadata (admin-only). | `owner` (required), `repo` (required), `page`, `limit` |
| `forgejo_tags_list` | read | List repository tags with their commit targets (admin-only). | `owner` (required), `repo` (required), `page`, `limit` |
| `forgejo_releases_list` | read | List releases and release asset metadata; does not download assets (admin-only). | `owner` (required), `repo` (required), `page`, `limit` |
| `forgejo_tree_list` | read | List a Git tree's file paths/types/blob SHAs, preserving tree truncation and paging metadata. | `owner` (required), `repo` (required), `sha` (required), `recursive`, `page`, `limit` |
| `forgejo_actions_runs_list` | read | List Actions workflow runs with status/conclusion (admin-only). | `owner` (required), `repo` (required), `page`, `limit` |
| `forgejo_actions_run_get` | read | Read one Actions run's status, conclusion and metadata (admin-only). | `owner` (required), `repo` (required), `run_id` (required) |
| `forgejo_actions_run_jobs` | read | List jobs and step statuses for one Actions run; does not read job logs (admin-only). | `owner` (required), `repo` (required), `run_id` (required), `page`, `limit` |
| `prometheus_query` | read | Run a read-only instant PromQL query against Prometheus (admin-only). | `promql` (required) |
| `prometheus_alerts` | read | List active firing or pending Prometheus alerts (admin-only). | `state`, `alertname` |
| `prometheus_targets_down` | read | List scrape targets whose health is not 'up' in Prometheus (admin-only). | none |
| `prometheus_query_range` | read | Evaluate PromQL over an explicit interval (Unix seconds or timezone-qualified RFC3339); at most 1000 points per series. | `promql` (required), `start` (required), `end` (required), `step_seconds`, `limit` |
| `prometheus_labels` | read | Discover metric label names, optionally restricted to selectors and a time range. | `selectors`, `start`, `end`, `limit` |
| `prometheus_label_values` | read | Discover values for one conventional Prometheus label name (including __name__). | `label` (required), `selectors`, `start`, `end`, `limit` |
| `prometheus_series` | read | List matching time-series label sets; requires at least one selector. | `selectors` (required), `start`, `end`, `limit` |
| `prometheus_snapshot_create` | write | Create a TSDB snapshot (admin-only; backend --web.enable-admin-api required). | `skip_head` |
| `prometheus_series_delete` | write | Delete matching metric samples in an explicit time range (admin API required). | `selectors` (required), `start` (required), `end` (required) |
| `prometheus_tombstones_clean` | write | Physically remove samples previously marked deleted (admin API required). | none |
| `loki_query_errors` | read | Read recent error logs (admin-only; excludes private AI streams). | `host`, `unit`, `minutes`, `limit` |
| `loki_query_logs` | read | Read recent logs with an optional literal text filter; private AI streams excluded. | `host`, `unit`, `contains`, `minutes`, `limit` |
| `loki_query_logql` | read | Run LogQL over recent logs/metrics, adding mandatory private-AI-stream exclusions to EVERY selector. | `query` (required), `minutes`, `limit`, `step_seconds` |
| `loki_logs_write` | write | Append labelled log entries to Loki (admin-only; timestamps are nanosecond strings). | `labels` (required), `lines` (required), `timestamp_ns` |
| `mcp_health_check` | read | Check configured services accessible to this API key; report status and latency, never data or secrets. | none |
