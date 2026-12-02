package services

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ilnmors/ilnmors-mcp/internal/catalog"
	"github.com/ilnmors/ilnmors-mcp/internal/config"
	"github.com/ilnmors/ilnmors-mcp/internal/reqctx"
)

// Frozen Python adapter contracts: tool names, annotations, required arguments,
// argument types and defaults, and descriptions.
const wave4aBookstackContracts = `[{"name":"bookstack_search","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["query"],"args":{"query":{"type":"string"},"count":{"type":"integer","default":10},"page":{"type":"integer","default":1}},"description":"Search BookStack books, chapters, and pages; page is the 1-based result page (read-only)."},{"name":"bookstack_page_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["page_id"],"args":{"page_id":{"type":"integer"}},"description":"Read a BookStack page visible to the logged-in user by numeric ID (read-only)."},{"name":"bookstack_pages_find","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"slug":{"type":"string","default":""},"url":{"type":"string","default":""},"book_id":{"type":"integer","default":0}},"description":"Read a page by slug or by a same-origin BookStack page URL; provide exactly one of slug/url (read-only)."},{"name":"bookstack_book_tree_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["book_id"],"args":{"book_id":{"type":"integer"},"max_pages":{"type":"integer","default":100}},"description":"Read a book's full chapter/page tree, bounded by max_pages (read-only)."},{"name":"bookstack_books_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"count":{"type":"integer","default":25},"offset":{"type":"integer","default":0}},"description":"List BookStack books visible to the logged-in user with offset/count paging (read-only)."},{"name":"bookstack_book_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["book_id"],"args":{"book_id":{"type":"integer"}},"description":"Read a BookStack book and its top-level contents (read-only)."},{"name":"bookstack_chapters_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"book_id":{"type":"integer","default":0},"count":{"type":"integer","default":25},"offset":{"type":"integer","default":0}},"description":"List BookStack chapters, optionally scoped to one book, with offset/count paging (read-only)."},{"name":"bookstack_chapter_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["chapter_id"],"args":{"chapter_id":{"type":"integer"}},"description":"Read a BookStack chapter and its page list (read-only)."},{"name":"bookstack_pages_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"book_id":{"type":"integer","default":0},"chapter_id":{"type":"integer","default":0},"count":{"type":"integer","default":25},"offset":{"type":"integer","default":0}},"description":"List BookStack pages, optionally scoped to a book or chapter, with offset/count paging (read-only)."},{"name":"bookstack_book_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["name"],"args":{"name":{"type":"string"},"description":{"type":"string","default":""},"tags":{"type":["array","null"],"items":{"type":"string"},"default":null}},"description":"Create a BookStack book. Tags use \"Name=Value\" or \"Name\" strings."},{"name":"bookstack_book_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["book_id"],"args":{"book_id":{"type":"integer"},"name":{"type":["string","null"],"default":null},"description":{"type":["string","null"],"default":null},"tags":{"type":["array","null"],"items":{"type":"string"},"default":null}},"description":"Update a BookStack book; omitted fields are unchanged, description=\"\" clears it."},{"name":"bookstack_book_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["book_id"],"args":{"book_id":{"type":"integer"}},"description":"Delete a BookStack book (moves it to the recycle bin)."},{"name":"bookstack_chapter_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["book_id","name"],"args":{"book_id":{"type":"integer"},"name":{"type":"string"},"description":{"type":"string","default":""},"priority":{"type":["integer","null"],"default":null},"tags":{"type":["array","null"],"items":{"type":"string"},"default":null}},"description":"Create a BookStack chapter inside a book."},{"name":"bookstack_chapter_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["chapter_id"],"args":{"chapter_id":{"type":"integer"},"book_id":{"type":["integer","null"],"default":null},"name":{"type":["string","null"],"default":null},"description":{"type":["string","null"],"default":null},"priority":{"type":["integer","null"],"default":null},"tags":{"type":["array","null"],"items":{"type":"string"},"default":null}},"description":"Update a BookStack chapter; book_id moves it, description=\"\" clears it."},{"name":"bookstack_chapter_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["chapter_id"],"args":{"chapter_id":{"type":"integer"}},"description":"Delete a BookStack chapter (moves it to the recycle bin)."},{"name":"bookstack_page_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["name","content"],"args":{"name":{"type":"string"},"content":{"type":"string"},"book_id":{"type":"integer","default":0},"chapter_id":{"type":"integer","default":0},"format":{"type":"string","default":"markdown"},"priority":{"type":["integer","null"],"default":null},"tags":{"type":["array","null"],"items":{"type":"string"},"default":null}},"description":"Create a BookStack page in a book or chapter. format: markdown|html."},{"name":"bookstack_page_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["page_id"],"args":{"page_id":{"type":"integer"},"name":{"type":["string","null"],"default":null},"content":{"type":["string","null"],"default":null},"format":{"type":"string","default":"markdown"},"book_id":{"type":["integer","null"],"default":null},"chapter_id":{"type":["integer","null"],"default":null},"priority":{"type":["integer","null"],"default":null},"tags":{"type":["array","null"],"items":{"type":"string"},"default":null}},"description":"Update a BookStack page; book_id/chapter_id move it, content replaces the body."},{"name":"bookstack_page_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["page_id"],"args":{"page_id":{"type":"integer"}},"description":"Delete a BookStack page (moves it to the recycle bin)."},{"name":"bookstack_images_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"count":{"type":"integer","default":25},"offset":{"type":"integer","default":0}},"description":"List BookStack gallery and drawio images visible to the logged-in user, with offset/count paging (read-only)."},{"name":"bookstack_image_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["image_id"],"args":{"image_id":{"type":"integer"}},"description":"Read a BookStack image's details, including embed content and thumbnail links (read-only)."},{"name":"bookstack_image_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["image_id","name"],"args":{"image_id":{"type":"integer"},"name":{"type":"string"}},"description":"Rename a BookStack gallery or drawio image (replacing the image file is upstream-only)."},{"name":"bookstack_image_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["image_id"],"args":{"image_id":{"type":"integer"}},"description":"Delete a BookStack gallery or drawio image (page content keeps its broken reference)."},{"name":"bookstack_image_transfer_info_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{},"description":"Return the raw-byte upload endpoint, parameters and limits for bookstack/image uploads (read-only)."},{"name":"bookstack_attachments_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"count":{"type":"integer","default":25},"offset":{"type":"integer","default":0}},"description":"List BookStack attachments visible to the logged-in user, with offset/count paging (read-only)."},{"name":"bookstack_attachment_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["attachment_id"],"args":{"attachment_id":{"type":"integer"}},"description":"Read a BookStack attachment; link attachments return their link, file attachments point at the download transfer kind (read-only)."},{"name":"bookstack_attachment_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["name","uploaded_to","link"],"args":{"name":{"type":"string"},"uploaded_to":{"type":"integer"},"link":{"type":"string"}},"description":"Create a BookStack link attachment on a page. File attachments are uploaded through the bookstack/attachment transfer kind instead."},{"name":"bookstack_attachment_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["attachment_id"],"args":{"attachment_id":{"type":"integer"},"name":{"type":["string","null"],"default":null},"uploaded_to":{"type":["integer","null"],"default":null},"link":{"type":["string","null"],"default":null}},"description":"Update a BookStack attachment; uploaded_to moves it to another page (replacing the file is upstream-only)."},{"name":"bookstack_attachment_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["attachment_id"],"args":{"attachment_id":{"type":"integer"}},"description":"Delete a BookStack attachment and its stored file."},{"name":"bookstack_attachment_transfer_info_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{},"description":"Return the raw-byte endpoints, parameters and limits for bookstack/attachment upload and download (read-only)."},{"name":"bookstack_shelves_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"count":{"type":"integer","default":25},"offset":{"type":"integer","default":0}},"description":"List BookStack shelves visible to the logged-in user, with offset/count paging (read-only)."},{"name":"bookstack_shelf_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["shelf_id"],"args":{"shelf_id":{"type":"integer"}},"description":"Read a BookStack shelf with its visible book list (read-only)."},{"name":"bookstack_shelf_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["name"],"args":{"name":{"type":"string"},"description":{"type":"string","default":""},"tags":{"type":["array","null"],"items":{"type":"string"},"default":null},"books":{"type":["array","null"],"items":{"type":"integer"},"default":null}},"description":"Create a BookStack shelf. Tags use \"Name=Value\" strings; books lists book IDs added in order."},{"name":"bookstack_shelf_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["shelf_id"],"args":{"shelf_id":{"type":"integer"},"name":{"type":["string","null"],"default":null},"description":{"type":["string","null"],"default":null},"tags":{"type":["array","null"],"items":{"type":"string"},"default":null},"books":{"type":["array","null"],"items":{"type":"integer"},"default":null}},"description":"Update a BookStack shelf; books replaces the shelf's book assignment (empty list clears it)."},{"name":"bookstack_shelf_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["shelf_id"],"args":{"shelf_id":{"type":"integer"}},"description":"Delete a BookStack shelf (its books are not deleted)."},{"name":"bookstack_book_export_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["book_id"],"args":{"book_id":{"type":"integer"},"format":{"type":"string","default":"markdown"},"offset":{"type":"integer","default":0}},"description":"Read a BookStack book's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only)."},{"name":"bookstack_chapter_export_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["chapter_id"],"args":{"chapter_id":{"type":"integer"},"format":{"type":"string","default":"markdown"},"offset":{"type":"integer","default":0}},"description":"Read a BookStack chapter's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only)."},{"name":"bookstack_page_export_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["page_id"],"args":{"page_id":{"type":"integer"},"format":{"type":"string","default":"markdown"},"offset":{"type":"integer","default":0}},"description":"Read a BookStack page's export as markdown or plaintext, in bounded chunks; continue with next_offset (read-only)."},{"name":"bookstack_export_transfer_info_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{},"description":"Return the raw-byte download endpoint, parameters and formats for bookstack/export downloads (read-only)."}]`

const wave4aForgejoContracts = `[{"name":"forgejo_repos_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{"limit":{"type":"integer","default":30},"page":{"type":"integer","default":1}},"description":"List Forgejo repositories visible to the logged-in admin user (admin-only, read-only)."},{"name":"forgejo_repo_get","read":true,"destructive":false,"idempotent":true,"open_world":false,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"}},"description":"Get one Forgejo repository by owner and repo name (admin-only, read-only)."},{"name":"forgejo_repo_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["name"],"args":{"name":{"type":"string"},"description":{"type":"string","default":""},"private":{"type":"boolean","default":true},"auto_init":{"type":"boolean","default":true},"default_branch":{"type":"string","default":""}},"description":"Create a repository owned by the Forgejo token user (admin-only, write)."},{"name":"forgejo_repo_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"description":{"type":["string","null"],"default":null},"private":{"type":["boolean","null"],"default":null},"archived":{"type":["boolean","null"],"default":null},"default_branch":{"type":["string","null"],"default":null}},"description":"Edit a Forgejo repository's description, visibility, archive state or default branch (write)."},{"name":"forgejo_repo_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"}},"description":"Delete a Forgejo repository (admin-only; requires repo ownership, write)."},{"name":"forgejo_issues_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"state":{"type":"string","default":"open"},"limit":{"type":"integer","default":20},"page":{"type":"integer","default":1}},"description":"List issues/PRs in a Forgejo repository (admin-only, read-only)."},{"name":"forgejo_issue_get","read":true,"destructive":false,"idempotent":true,"open_world":false,"required":["owner","repo","index"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"}},"description":"Get one Forgejo issue/PR by index (admin-only, read-only)."},{"name":"forgejo_issue_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["owner","repo","title"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"title":{"type":"string"},"body":{"type":"string","default":""},"labels":{"type":["array","null"],"items":{"type":"integer"},"default":null}},"description":"Create a Forgejo issue in a repository (admin-only, write)."},{"name":"forgejo_issue_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","index"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"},"title":{"type":["string","null"],"default":null},"body":{"type":["string","null"],"default":null},"state":{"type":"string","default":""}},"description":"Edit or open/close a Forgejo issue (admin-only, write)."},{"name":"forgejo_issue_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","index"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"}},"description":"Delete a Forgejo issue (admin-only; requires repository admin, write)."},{"name":"forgejo_issue_comment_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["owner","repo","index","body"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"},"body":{"type":"string"}},"description":"Create a comment on a Forgejo issue (admin-only, write)."},{"name":"forgejo_issue_comment_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","comment_id","body"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"comment_id":{"type":"integer"},"body":{"type":"string"}},"description":"Edit a Forgejo issue comment by comment id (admin-only, write)."},{"name":"forgejo_issue_comment_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","comment_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"comment_id":{"type":"integer"}},"description":"Delete a Forgejo issue comment by comment id (admin-only, write)."},{"name":"forgejo_file_get","read":true,"destructive":false,"idempotent":true,"open_world":false,"required":["owner","repo","path"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"path":{"type":"string"},"ref":{"type":"string","default":""}},"description":"Read a Forgejo repository file (or list a directory) by path (admin-only, read-only)."},{"name":"forgejo_file_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["owner","repo","path","content","message"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"path":{"type":"string"},"content":{"type":"string"},"message":{"type":"string"},"branch":{"type":"string","default":""}},"description":"Create a file in a Forgejo repository with base64-encoded content (admin-only, write)."},{"name":"forgejo_file_update","read":false,"destructive":true,"idempotent":false,"open_world":true,"required":["owner","repo","path","content","message","sha"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"path":{"type":"string"},"content":{"type":"string"},"message":{"type":"string"},"sha":{"type":"string"},"branch":{"type":"string","default":""}},"description":"Update a Forgejo file using the current blob SHA (admin-only, write)."},{"name":"forgejo_file_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","path","message","sha"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"path":{"type":"string"},"message":{"type":"string"},"sha":{"type":"string"},"branch":{"type":"string","default":""}},"description":"Delete a Forgejo file using the current blob SHA (admin-only, write)."},{"name":"forgejo_commits_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"limit":{"type":"integer","default":10},"page":{"type":"integer","default":1}},"description":"List recent commits in a Forgejo repository (admin-only, read-only)."},{"name":"forgejo_branches_list","read":true,"destructive":false,"idempotent":true,"open_world":false,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"page":{"type":"integer","default":1},"limit":{"type":"integer","default":30}},"description":"List repository branches and their commit metadata (admin-only)."},{"name":"forgejo_tags_list","read":true,"destructive":false,"idempotent":true,"open_world":false,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"page":{"type":"integer","default":1},"limit":{"type":"integer","default":30}},"description":"List repository tags with their commit targets (admin-only)."},{"name":"forgejo_releases_list","read":true,"destructive":false,"idempotent":true,"open_world":false,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"page":{"type":"integer","default":1},"limit":{"type":"integer","default":30}},"description":"List releases and release asset metadata; does not download assets (admin-only)."},{"name":"forgejo_tree_entries_list","read":true,"destructive":false,"idempotent":true,"open_world":false,"required":["owner","repo","sha"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"sha":{"type":"string"},"recursive":{"type":"boolean","default":false},"page":{"type":"integer","default":1},"limit":{"type":"integer","default":50}},"description":"List a Git tree's file paths/types/blob SHAs, preserving tree truncation and paging metadata."},{"name":"forgejo_actions_runs_list","read":true,"destructive":false,"idempotent":true,"open_world":false,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"page":{"type":"integer","default":1},"limit":{"type":"integer","default":30}},"description":"List Actions workflow runs with status/conclusion (admin-only)."},{"name":"forgejo_actions_run_get","read":true,"destructive":false,"idempotent":true,"open_world":false,"required":["owner","repo","run_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"run_id":{"type":"integer"}},"description":"Read one Actions run's status, conclusion and metadata (admin-only)."},{"name":"forgejo_actions_run_jobs_list","read":true,"destructive":false,"idempotent":true,"open_world":false,"required":["owner","repo","run_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"run_id":{"type":"integer"},"page":{"type":"integer","default":1},"limit":{"type":"integer","default":30}},"description":"List jobs and step statuses for one Actions run; does not read job logs (admin-only)."},{"name":"forgejo_pulls_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"state":{"type":"string","default":"open"},"limit":{"type":"integer","default":20},"page":{"type":"integer","default":1}},"description":"List pull requests in a Forgejo repository with state and paging metadata (admin-only, read-only)."},{"name":"forgejo_pull_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo","index"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"}},"description":"Read one Forgejo pull request: branches, labels, assignees, merge state (admin-only, read-only)."},{"name":"forgejo_pull_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["owner","repo","title","head","base"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"title":{"type":"string"},"head":{"type":"string"},"base":{"type":"string"},"body":{"type":"string","default":""},"assignees":{"type":["array","null"],"items":{"type":"string"},"default":null},"labels":{"type":["array","null"],"items":{"type":"integer"},"default":null},"milestone":{"type":["integer","null"],"default":null}},"description":"Open a Forgejo pull request from head branch into base branch (admin-only, write)."},{"name":"forgejo_pull_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","index"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"},"title":{"type":["string","null"],"default":null},"body":{"type":["string","null"],"default":null},"state":{"type":"string","default":""},"base":{"type":"string","default":""},"assignees":{"type":["array","null"],"items":{"type":"string"},"default":null},"labels":{"type":["array","null"],"items":{"type":"integer"},"default":null},"milestone":{"type":["integer","null"],"default":null}},"description":"Edit a Forgejo pull request or open/close it; labels and assignees replace the current ones (admin-only, write)."},{"name":"forgejo_pull_files_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo","index"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"},"limit":{"type":"integer","default":20},"page":{"type":"integer","default":1}},"description":"List the changed files of a Forgejo pull request with additions/deletions (admin-only, read-only)."},{"name":"forgejo_pull_diff_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo","index"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"},"offset":{"type":"integer","default":0},"chunk_size":{"type":"integer","default":0}},"description":"Read a bounded chunk of a Forgejo pull request's unified diff; continue with next_offset (admin-only, read-only)."},{"name":"forgejo_pull_merge","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","index"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"},"do":{"type":"string","default":"merge"},"merge_title_field":{"type":"string","default":""},"merge_message_field":{"type":"string","default":""},"delete_branch_after_merge":{"type":"boolean","default":false},"force_merge":{"type":"boolean","default":false}},"description":"Merge a Forgejo pull request (admin-only, destructive: merging is final upstream; do is merge, rebase, rebase-merge, squash, fast-forward-only or manually-merged)."},{"name":"forgejo_pull_reviews_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo","index"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"},"limit":{"type":"integer","default":20},"page":{"type":"integer","default":1}},"description":"List the reviews of a Forgejo pull request with their approval state (admin-only, read-only)."},{"name":"forgejo_pull_review_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["owner","repo","index","event"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"},"event":{"type":"string"},"body":{"type":"string","default":""},"commit_id":{"type":"string","default":""}},"description":"Review a Forgejo pull request: event APPROVED, REQUEST_CHANGES, COMMENT or PENDING with a body (admin-only, write)."},{"name":"forgejo_labels_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"limit":{"type":"integer","default":30},"page":{"type":"integer","default":1}},"description":"List a Forgejo repository's labels with colors and paging metadata (admin-only, read-only)."},{"name":"forgejo_label_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["owner","repo","name","color"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"name":{"type":"string"},"color":{"type":"string"},"description":{"type":"string","default":""},"exclusive":{"type":"boolean","default":false}},"description":"Create a label in a Forgejo repository; color is a six-digit hex value (admin-only, write)."},{"name":"forgejo_label_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","label_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"label_id":{"type":"integer"},"name":{"type":["string","null"],"default":null},"color":{"type":["string","null"],"default":null},"description":{"type":["string","null"],"default":null},"exclusive":{"type":["boolean","null"],"default":null}},"description":"Update one Forgejo repository label; omitted fields are unchanged (admin-only, write)."},{"name":"forgejo_label_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","label_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"label_id":{"type":"integer"}},"description":"Delete one Forgejo repository label and remove it from issues (admin-only, destructive)."},{"name":"forgejo_issue_labels_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo","index"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"}},"description":"List the labels currently attached to one Forgejo issue or pull request (admin-only, read-only)."},{"name":"forgejo_issue_label_add","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["owner","repo","index","labels"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"},"labels":{"type":"array","items":{"type":"integer"}}},"description":"Attach existing labels to one Forgejo issue or pull request by label id (admin-only, write)."},{"name":"forgejo_issue_labels_replace","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","index","labels"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"},"labels":{"type":"array","items":{"type":"integer"}}},"description":"Replace all labels on one Forgejo issue or pull request; labels not listed are removed (admin-only, destructive)."},{"name":"forgejo_issue_label_remove","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","index","label_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"index":{"type":"integer"},"label_id":{"type":"integer"}},"description":"Remove one label from a Forgejo issue or pull request; the label itself is kept (admin-only, write)."},{"name":"forgejo_milestones_list","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"state":{"type":"string","default":"open"},"limit":{"type":"integer","default":30},"page":{"type":"integer","default":1}},"description":"List a Forgejo repository's milestones with state and due dates (admin-only, read-only)."},{"name":"forgejo_milestone_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo","milestone_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"milestone_id":{"type":"integer"}},"description":"Read one Forgejo milestone by id (admin-only, read-only)."},{"name":"forgejo_milestone_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["owner","repo","title"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"title":{"type":"string"},"description":{"type":"string","default":""},"due_on":{"type":"string","default":""},"state":{"type":"string","default":""}},"description":"Create a Forgejo milestone; due_on is RFC 3339 and state open or closed (admin-only, write)."},{"name":"forgejo_milestone_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","milestone_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"milestone_id":{"type":"integer"},"title":{"type":["string","null"],"default":null},"description":{"type":["string","null"],"default":null},"due_on":{"type":"string","default":""},"state":{"type":"string","default":""}},"description":"Update one Forgejo milestone or open/close it; omitted fields are unchanged (admin-only, write)."},{"name":"forgejo_milestone_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","milestone_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"milestone_id":{"type":"integer"}},"description":"Delete one Forgejo milestone; issues keep their state (admin-only, destructive)."},{"name":"forgejo_release_create","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["owner","repo","tag_name"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"tag_name":{"type":"string"},"name":{"type":"string","default":""},"body":{"type":"string","default":""},"target_commitish":{"type":"string","default":""},"draft":{"type":"boolean","default":false},"prerelease":{"type":"boolean","default":false}},"description":"Create a Forgejo release for a tag (admin-only, write)."},{"name":"forgejo_release_update","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","release_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"release_id":{"type":"integer"},"tag_name":{"type":["string","null"],"default":null},"name":{"type":["string","null"],"default":null},"body":{"type":["string","null"],"default":null},"target_commitish":{"type":["string","null"],"default":null},"draft":{"type":["boolean","null"],"default":null},"prerelease":{"type":["boolean","null"],"default":null}},"description":"Update one Forgejo release; omitted fields are unchanged (admin-only, write)."},{"name":"forgejo_release_delete","read":false,"destructive":true,"idempotent":true,"open_world":true,"required":["owner","repo","release_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"release_id":{"type":"integer"}},"description":"Delete one Forgejo release (the tag and its assets are not removed with it) (admin-only, destructive)."},{"name":"forgejo_release_transfer_info_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":[],"args":{},"description":"Show the raw-byte route to upload a Forgejo release asset. Never send file bytes through the model."},{"name":"forgejo_actions_job_log_get","read":true,"destructive":false,"idempotent":true,"open_world":true,"required":["owner","repo","job_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"job_id":{"type":"integer"},"offset":{"type":"integer","default":0},"chunk_size":{"type":"integer","default":0}},"description":"Read a bounded chunk of one Forgejo Actions job's log; continue with next_offset (admin-only, read-only)."},{"name":"forgejo_actions_job_rerun","read":false,"destructive":false,"idempotent":false,"open_world":true,"required":["owner","repo","job_id"],"args":{"owner":{"type":"string"},"repo":{"type":"string"},"job_id":{"type":"integer"}},"description":"Rerun one Forgejo Actions job (admin-only, write: starts a fresh run consuming runner minutes)."}]`

type wave4aToolContract struct {
	Name        string                    `json:"name"`
	Read        bool                      `json:"read"`
	Destructive bool                      `json:"destructive"`
	Idempotent  bool                      `json:"idempotent"`
	OpenWorld   bool                      `json:"open_world"`
	Required    []string                  `json:"required"`
	Args        map[string]map[string]any `json:"args"`
	Description string                    `json:"description"`
}

func wave4aConfig(base string) *config.AppConfig {
	cfg := &config.AppConfig{
		Server:   config.DefaultServerConfig(),
		Services: map[string]map[string]any{},
		Users:    map[string]map[string]map[string]any{},
	}
	cfg.Server.DefaultMaxChars = 100000
	cfg.Services["bookstack"] = map[string]any{"base_url": base}
	cfg.Services["forgejo"] = map[string]any{"base_url": base}
	cfg.Users["alice@example.com"] = map[string]map[string]any{
		"bookstack": {"token_id": "alice-id", "token_secret": "alice-secret"},
		"forgejo":   {"token": "alice-forgejo"},
	}
	return cfg
}

func wave4aAdmin(email string) context.Context {
	return reqctx.WithUser(context.Background(), reqctx.RequestUser{Email: email, Role: reqctx.RoleAdmin})
}

func wave4aUser(email string) context.Context {
	return reqctx.WithUser(context.Background(), reqctx.RequestUser{Email: email, Role: reqctx.RoleUser})
}

func wave4aCatalog(cfg *config.AppConfig, client *http.Client) *catalog.Catalog {
	cat := catalog.NewCatalog()
	cat = RegisterBookstack(cat, cfg, nil, client)
	return RegisterForgejo(cat, cfg, nil, client)
}

func wave4aCall(t *testing.T, cat *catalog.Catalog, ctx context.Context, name string, args map[string]any) (string, error) {
	t.Helper()
	tool, ok := cat.Get(name)
	if !ok {
		t.Fatalf("missing tool %s", name)
	}
	value, err := tool.Handler(ctx, args)
	if err != nil {
		return "", err
	}
	text, ok := value.(string)
	if !ok {
		t.Fatalf("%s result type %T", name, value)
	}
	return text, nil
}

func wave4aJSON(t *testing.T, text string) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal([]byte(text), &object); err != nil {
		t.Fatalf("expected JSON, got %q: %v", text, err)
	}
	return object
}

func wave4aReply(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func wave4aBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.NewDecoder(r.Body).Decode(&object); err != nil {
		t.Errorf("request JSON: %v", err)
	}
	return object
}

func wave4aWantContains(t *testing.T, text, want string) {
	t.Helper()
	if !strings.Contains(text, want) {
		t.Fatalf("result %q does not contain %q", text, want)
	}
}

func TestWave4ACatalogContracts(t *testing.T) {
	var specs []wave4aToolContract
	for _, raw := range []string{wave4aBookstackContracts, wave4aForgejoContracts} {
		var group []wave4aToolContract
		if err := json.Unmarshal([]byte(raw), &group); err != nil {
			t.Fatal(err)
		}
		specs = append(specs, group...)
	}
	cat := wave4aCatalog(wave4aConfig("http://example.invalid"), nil)
	if cat.Len() != len(specs) {
		t.Fatalf("got %d tools, want %d", cat.Len(), len(specs))
	}
	for _, spec := range specs {
		spec := spec
		t.Run(spec.Name, func(t *testing.T) {
			tool, ok := cat.Get(spec.Name)
			if !ok {
				t.Fatal("tool missing")
			}
			if tool.ReadOnly != spec.Read || tool.Destructive != spec.Destructive || tool.Idempotent != spec.Idempotent || tool.OpenWorld != spec.OpenWorld {
				t.Errorf("annotations=%+v expected read=%v destructive=%v idempotent=%v open_world=%v",
					tool.Annotations(), spec.Read, spec.Destructive, spec.Idempotent, spec.OpenWorld)
			}
			if tool.Description != spec.Description {
				t.Errorf("description=%q want %q", tool.Description, spec.Description)
			}
			var schema struct {
				Properties map[string]map[string]any `json:"properties"`
				Required   []string                  `json:"required"`
			}
			if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
				t.Fatal(err)
			}
			if len(spec.Required) != len(schema.Required) {
				t.Errorf("required=%v want %v", schema.Required, spec.Required)
			} else {
				for _, name := range spec.Required {
					found := false
					for _, got := range schema.Required {
						if got == name {
							found = true
							break
						}
					}
					if !found {
						t.Errorf("required=%v want %v", schema.Required, spec.Required)
					}
				}
			}
			if len(schema.Properties) != len(spec.Args) {
				t.Errorf("property count=%d want %d (%v)", len(schema.Properties), len(spec.Args), schema.Properties)
			}
			for arg, want := range spec.Args {
				got, ok := schema.Properties[arg]
				if !ok {
					t.Errorf("missing argument %s", arg)
					continue
				}
				if !reflect.DeepEqual(got["type"], want["type"]) {
					t.Errorf("%s type=%v want %v", arg, got["type"], want["type"])
				}
				if items, ok := want["items"]; ok && !reflect.DeepEqual(got["items"], items) {
					t.Errorf("%s items=%v want %v", arg, got["items"], items)
				}
				if def, exists := want["default"]; exists && def != nil && !reflect.DeepEqual(got["default"], def) {
					t.Errorf("%s default=%v want %v", arg, got["default"], def)
				}
			}
		})
	}
	for _, registrar := range []ServiceRegistrar{RegisterBookstack, RegisterForgejo} {
		if got := registrar(catalog.NewCatalog(), &config.AppConfig{}, nil, nil); got.Len() != 0 {
			t.Error("unconfigured adapter registered tools")
		}
	}
}

// ---------------------------------------------------------------------------
// BookStack
// ---------------------------------------------------------------------------

func TestBookstackEnablementAndAuth(t *testing.T) {
	if got := RegisterBookstack(catalog.NewCatalog(), wave4aConfig(""), nil, nil); got.Len() != 0 {
		t.Fatal("registered without base_url")
	}
	cfg := wave4aConfig("")
	cfg.Services["bookstack"] = map[string]any{"base_url": "http://example.invalid"}
	delete(cfg.Users, "alice@example.com")
	if got := RegisterBookstack(catalog.NewCatalog(), cfg, nil, nil); got.Len() != 0 {
		t.Fatal("registered without credentials")
	}

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/api/books" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Token alice-id:alice-secret" {
			t.Errorf("authorization=%q", got)
		}
		wave4aReply(w, map[string]any{"data": []any{}, "total": 0})
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())

	if _, err := wave4aCall(t, cat, wave4aAdmin("bob@example.com"), "bookstack_books_list", map[string]any{}); err == nil ||
		!strings.Contains(err.Error(), "BookStack is not configured for user bob@example.com.") {
		t.Fatalf("missing credential error: %v", err)
	}
	if requests.Load() != 0 {
		t.Fatal("missing credentials reached upstream")
	}
	text, err := wave4aCall(t, cat, wave4aAdmin("alice@example.com"), "bookstack_books_list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["count"] != float64(0) || object["has_more"] != false {
		t.Errorf("result=%v", object)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests=%d", requests.Load())
	}
}

func TestBookstackSearch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/search" || q.Get("query") != "alpha beta" || q.Get("count") != "2" || q.Get("page") != "2" {
			t.Errorf("request %s %v", r.URL.Path, q)
		}
		wave4aReply(w, map[string]any{
			"data": []any{
				map[string]any{"id": 1, "type": "page", "name": "P", "url": "u", "preview_html": map[string]any{"content": "preview"}},
				map[string]any{"id": 2, "type": "book", "name": "B", "url": "v"},
			},
			"total": 5,
		})
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	text, err := wave4aCall(t, cat, wave4aAdmin("alice@example.com"), "bookstack_search",
		map[string]any{"query": "alpha beta", "count": 2, "page": 2})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["count"] != float64(2) || object["total"] != float64(5) || object["has_more"] != true || object["next_page"] != float64(3) {
		t.Errorf("result=%v", object)
	}
	results := object["results"].([]any)
	first := results[0].(map[string]any)
	second := results[1].(map[string]any)
	if first["preview"] != "preview" || second["preview"] != nil {
		t.Errorf("previews=%v / %v", first["preview"], second["preview"])
	}

	text, err = wave4aCall(t, cat, wave4aAdmin("alice@example.com"), "bookstack_search",
		map[string]any{"query": "x", "count": 0})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error searching BookStack: ValueError: count must be between 1 and 25.")

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wave4aReply(w, map[string]any{"data": map[string]any{}})
	}))
	defer bad.Close()
	badCat := wave4aCatalog(wave4aConfig(bad.URL), bad.Client())
	text, err = wave4aCall(t, badCat, wave4aAdmin("alice@example.com"), "bookstack_search", map[string]any{"query": "x"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "ValueError: unexpected BookStack search response shape")
}

func TestBookstackPageGetText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/pages/1":
			wave4aReply(w, map[string]any{"id": 1, "name": "Markdown", "updated_at": "t", "markdown": "line1\n\n\n\nline2"})
		case "/api/pages/2":
			wave4aReply(w, map[string]any{"id": 2, "name": "HTML", "updated_at": "t", "html": "<p>Hello world</p><p>second</p>"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())

	text, err := wave4aCall(t, cat, wave4aAdmin("alice@example.com"), "bookstack_page_get", map[string]any{"page_id": 1})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["content"] != "line1\n\nline2" {
		t.Errorf("markdown content=%q", object["content"])
	}
	text, err = wave4aCall(t, cat, wave4aAdmin("alice@example.com"), "bookstack_page_get", map[string]any{"page_id": 2})
	if err != nil {
		t.Fatal(err)
	}
	content := wave4aJSON(t, text)["content"].(string)
	if strings.Contains(content, "<p>") || !strings.Contains(content, "Hello world") || !strings.Contains(content, "second") {
		t.Errorf("html content=%q", content)
	}
	text, err = wave4aCall(t, cat, wave4aAdmin("alice@example.com"), "bookstack_page_get", map[string]any{"page_id": 0})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error reading BookStack page: ValueError: page_id must be a positive integer.")
}

func TestBookstackBookTree(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/books/10" {
			http.NotFound(w, r)
			return
		}
		wave4aReply(w, map[string]any{
			"id": 10, "name": "Book", "slug": "book", "description": "d", "updated_at": "t",
			"contents": []any{
				map[string]any{"type": "chapter", "id": 1, "name": "C", "slug": "c", "url": "u",
					"pages": []any{
						map[string]any{"id": 11, "name": "P1", "slug": "p1", "url": "u1"},
						map[string]any{"id": 12, "name": "P2", "slug": "p2", "url": "u2"},
						map[string]any{"id": 13, "name": "P3", "slug": "p3", "url": "u3"},
					}},
				map[string]any{"type": "page", "id": 14, "name": "Loose", "slug": "loose", "url": "u4"},
			},
		})
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())

	text, err := wave4aCall(t, cat, wave4aAdmin("alice@example.com"), "bookstack_book_tree_get",
		map[string]any{"book_id": 10, "max_pages": 2})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["chapter_count"] != float64(1) || object["total_pages"] != float64(4) ||
		object["returned_pages"] != float64(2) || object["has_more"] != true || object["truncated"] != true {
		t.Errorf("tree=%v", object)
	}
	chapter := object["chapters"].([]any)[0].(map[string]any)
	if chapter["page_count"] != float64(3) || chapter["pages_omitted"] != float64(1) || len(chapter["pages"].([]any)) != 2 {
		t.Errorf("chapter=%v", chapter)
	}
	if len(object["pages"].([]any)) != 0 {
		t.Errorf("loose pages=%v", object["pages"])
	}

	text, err = wave4aCall(t, cat, wave4aAdmin("alice@example.com"), "bookstack_book_tree_get",
		map[string]any{"book_id": 10, "max_pages": 100})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["has_more"] != false || len(object["pages"].([]any)) != 1 || object["returned_pages"] != float64(4) {
		t.Errorf("full tree=%v", object)
	}
}

func TestBookstackParsePageURL(t *testing.T) {
	const base = "https://docs.example.com/wiki"
	cases := []struct {
		url, book, page, wantErr string
	}{
		{url: "https://docs.example.com/wiki/books/my-book/page/my-page", book: "my-book", page: "my-page"},
		{url: " https://docs.example.com/wiki/books/b/page/p?x=1 ", book: "b", page: "p"},
		{url: "", wantErr: "url is required."},
		{url: "ftp://docs.example.com/wiki/books/b/page/p", wantErr: "url must start with http:// or https://."},
		{url: "https://user:pw@docs.example.com/wiki/books/b/page/p", wantErr: "url must not contain credentials."},
		{url: "http://docs.example.com/wiki/books/b/page/p", wantErr: "url must be on the configured BookStack origin."},
		{url: "https://docs.example.com:8443/wiki/books/b/page/p", wantErr: "url must be on the configured BookStack origin."},
		{url: "https://docs.example.com/other/books/b/page/p", wantErr: "url must be under the configured BookStack base path."},
		{url: "https://docs.example.com/wiki/books/b/chapter/c", wantErr: "url must look like /books/{book-slug}/page/{page-slug}."},
		{url: "https://docs.example.com/wiki/books/a%20b/page/p", wantErr: "book slug contains unsupported characters."},
		{url: "https://docs.example.com/wiki/books/b/page/..", wantErr: "page slug contains unsupported characters."},
		{url: "https://docs.example.com/wiki/books/b/page/" + strings.Repeat("x", 260), wantErr: "page slug exceeds 255 characters."},
	}
	for _, test := range cases {
		book, page, err := bookstackParsePageURL(test.url, base)
		if test.wantErr != "" {
			if err == nil || err.Error() != test.wantErr {
				t.Errorf("%q: err=%v want %q", test.url, err, test.wantErr)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", test.url, err)
			continue
		}
		if book != test.book || page != test.page {
			t.Errorf("%q: got %s/%s", test.url, book, page)
		}
	}
	book, page, err := bookstackParsePageURL("https://docs.example.com/books/b/page/p", "https://docs.example.com")
	if err != nil || book != "b" || page != "p" {
		t.Errorf("root base: %s/%s %v", book, page, err)
	}
}

func TestBookstackPagesFind(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		q := r.URL.Query()
		switch r.URL.Path {
		case "/api/books":
			if q.Get("filter[slug]") != "b" {
				t.Errorf("book filter=%v", q)
			}
			wave4aReply(w, map[string]any{"data": []any{map[string]any{"id": 3}}, "total": 1})
		case "/api/pages":
			if q.Get("filter[slug]") == "ambiguous" {
				wave4aReply(w, map[string]any{"data": []any{
					map[string]any{"id": 1, "name": "A", "slug": "a"},
					map[string]any{"id": 2, "name": "B", "slug": "b"},
				}, "total": 2})
				return
			}
			if q.Get("filter[slug]") == "missing" {
				wave4aReply(w, map[string]any{"data": []any{}, "total": 0})
				return
			}
			if q.Get("filter[slug]") != "p" {
				t.Errorf("page filter=%v", q)
			}
			if q.Get("filter[book_id]") == "3" {
				wave4aReply(w, map[string]any{"data": []any{map[string]any{"id": 7}}, "total": 1})
				return
			}
			wave4aReply(w, map[string]any{"data": []any{map[string]any{"id": 7}}, "total": 1})
		case "/api/pages/7":
			wave4aReply(w, map[string]any{"id": 7, "name": "P", "slug": "p", "book_id": 3, "chapter_id": nil, "updated_at": "t", "markdown": "body"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "bookstack_pages_find", map[string]any{"slug": "p", "url": "https://x/books/b/page/p"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Provide exactly one of slug or url.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_pages_find", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Provide exactly one of slug or url.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_pages_find", map[string]any{"url": srv.URL + "/books/b/page/p", "book_id": 3})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "book_id cannot be combined with url.")

	text, err = wave4aCall(t, cat, ctx, "bookstack_pages_find", map[string]any{"slug": "p", "book_id": 3})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["found"] != true || object["id"] != float64(7) || object["content"] != "body" {
		t.Errorf("slug result=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_pages_find", map[string]any{"slug": "ambiguous"})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["ambiguous"] != true || len(object["matches"].([]any)) != 2 {
		t.Errorf("ambiguous=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_pages_find", map[string]any{"slug": "missing"})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["found"] != false || object["reason"] != "no visible page with that slug" {
		t.Errorf("missing=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_pages_find", map[string]any{"url": srv.URL + "/books/b/page/p"})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["found"] != true || object["book_id"] != float64(3) {
		t.Errorf("url result=%v", object)
	}
}

func TestBookstackLists(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/api/books":
			if q.Get("count") != "2" || q.Get("offset") != "5" {
				t.Errorf("book paging=%v", q)
			}
			wave4aReply(w, map[string]any{"data": []any{
				map[string]any{"id": 1, "name": "B1", "slug": "b1", "description": "d", "updated_at": "t"},
				map[string]any{"id": 2, "name": "B2", "slug": "b2"},
			}, "total": 10})
		case "/api/chapters":
			if q.Get("filter[book_id]") != "9" || q.Get("count") != "25" {
				t.Errorf("chapter paging=%v", q)
			}
			wave4aReply(w, map[string]any{"data": []any{
				map[string]any{"id": 3, "book_id": 9, "name": "C", "slug": "c", "priority": 2},
			}})
		case "/api/pages":
			if q.Get("filter[chapter_id]") != "4" {
				t.Errorf("page filter=%v", q)
			}
			wave4aReply(w, map[string]any{"data": []any{
				map[string]any{"id": 5, "book_id": 9, "chapter_id": 4, "name": "P", "slug": "p", "draft": false},
			}, "total": 1})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "bookstack_books_list", map[string]any{"count": 2, "offset": 5})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["count"] != float64(2) || object["total"] != float64(10) || object["has_more"] != true || object["next_offset"] != float64(7) {
		t.Errorf("books=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_chapters_list", map[string]any{"book_id": 9})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	chapter := object["chapters"].([]any)[0].(map[string]any)
	if chapter["priority"] != float64(2) || object["total"] != nil {
		t.Errorf("chapters=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_pages_list", map[string]any{"chapter_id": 4})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["has_more"] != false || object["next_offset"] != nil {
		t.Errorf("pages=%v", object)
	}
}

func TestBookstackBookAndChapterGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/books/5":
			wave4aReply(w, map[string]any{"id": 5, "name": "B", "slug": "b", "contents": []any{
				map[string]any{"type": "chapter", "id": 1, "name": "C", "slug": "c", "pages": []any{
					map[string]any{"id": 11, "name": "P1", "slug": "p1"},
					map[string]any{"id": 12, "name": "P2", "slug": "p2"},
				}},
				map[string]any{"type": "page", "id": 13, "name": "P3", "slug": "p3"},
			}})
		case "/api/chapters/6":
			wave4aReply(w, map[string]any{"id": 6, "book_id": 5, "name": "C2", "slug": "c2", "priority": 1,
				"pages": []any{map[string]any{"id": 21, "name": "P", "slug": "p"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "bookstack_book_get", map[string]any{"book_id": 5})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	contents := object["contents"].([]any)
	if len(contents) != 2 {
		t.Fatalf("contents=%v", contents)
	}
	chapter := contents[0].(map[string]any)
	if chapter["type"] != "chapter" || len(chapter["pages"].([]any)) != 2 {
		t.Errorf("chapter=%v", chapter)
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_chapter_get", map[string]any{"chapter_id": 6})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["page_count"] != float64(1) || len(object["pages"].([]any)) != 1 {
		t.Errorf("chapter get=%v", object)
	}
}

func TestBookstackWrites(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/books":
			body := wave4aBody(t, r)
			if body["name"] != "My Book" || body["description"] != "desc" {
				t.Errorf("book create body=%v", body)
			}
			tags := body["tags"].([]any)
			if len(tags) != 2 || tags[0].(map[string]any)["name"] != "a" || tags[0].(map[string]any)["value"] != "b" ||
				tags[1].(map[string]any)["name"] != "solo" || tags[1].(map[string]any)["value"] != "" {
				t.Errorf("tags=%v", tags)
			}
			wave4aReply(w, map[string]any{"id": 1, "name": "My Book", "slug": "my-book"})
		case r.Method == http.MethodPut && r.URL.Path == "/api/books/5":
			body := wave4aBody(t, r)
			if value, ok := body["description"]; !ok || value != "" {
				t.Errorf("book update body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 5, "name": "B", "slug": "b"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/books/5":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/chapters":
			body := wave4aBody(t, r)
			if body["book_id"] != float64(9) || body["name"] != "C" || body["priority"] != float64(0) {
				t.Errorf("chapter create body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 2, "book_id": 9, "name": "C", "slug": "c"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/pages":
			body := wave4aBody(t, r)
			if body["name"] != "P" || body["html"] != "<strong>x</strong>" || body["book_id"] != float64(3) {
				t.Errorf("page create body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 3, "book_id": 3, "name": "P", "slug": "p"})
		case r.Method == http.MethodPut && r.URL.Path == "/api/pages/4":
			body := wave4aBody(t, r)
			if value, ok := body["markdown"]; !ok || value != "" {
				t.Errorf("page update body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 4, "name": "P", "slug": "p"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/pages/4":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "bookstack_book_create",
		map[string]any{"name": " My Book ", "description": "desc", "tags": []any{"a=b", " solo ", ""}})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["created"] != true {
		t.Errorf("create=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_book_update", map[string]any{"book_id": 5})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error updating BookStack book: ValueError: Provide at least one field to update.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_book_update", map[string]any{"book_id": 5, "description": ""})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["updated"] != true {
		t.Errorf("update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_book_delete", map[string]any{"book_id": 5})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["deleted"] != true || object["id"] != float64(5) {
		t.Errorf("delete=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_chapter_create",
		map[string]any{"book_id": 9, "name": "C", "priority": 0, "tags": []any{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["created"] != true {
		t.Errorf("chapter create=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_page_create",
		map[string]any{"name": "P", "content": "<strong>x</strong>", "book_id": 3, "format": "HTML"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["created"] != true {
		t.Errorf("page create=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_page_create",
		map[string]any{"name": "P", "content": "x", "book_id": 1, "chapter_id": 2})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Provide book_id or chapter_id, not both.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_page_create", map[string]any{"name": "P", "content": "x"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "ValueError: Provide book_id or chapter_id.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_page_create",
		map[string]any{"name": "P", "content": "x", "book_id": 1, "format": "md"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "ValueError: format must be 'markdown' or 'html'.")

	text, err = wave4aCall(t, cat, ctx, "bookstack_page_update", map[string]any{"page_id": 4, "content": ""})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["updated"] != true {
		t.Errorf("page update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_page_update", map[string]any{"page_id": 4, "book_id": 1, "chapter_id": 2})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Provide book_id or chapter_id, not both.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_page_update", map[string]any{"page_id": 4})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Provide at least one field to update.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_page_delete", map[string]any{"page_id": 4})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["deleted"] != true {
		t.Errorf("page delete=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_book_create",
		map[string]any{"name": "B", "tags": []any{strings.Repeat("x", 129)}})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "ValueError: Tag names and values must be at most 128 characters.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_book_create", map[string]any{"name": "B", "tags": []any{"=x"}})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "ValueError: Tag names must not be empty.")
}

func TestBookstackImages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/image-gallery":
			q := r.URL.Query()
			if q.Get("count") != "3" || q.Get("offset") != "2" {
				t.Errorf("image paging=%v", q)
			}
			wave4aReply(w, map[string]any{"data": []any{
				map[string]any{"id": 1, "name": "I", "url": "u", "type": "gallery", "uploaded_to": 5, "updated_at": "t"},
			}, "total": 3})
		case r.Method == http.MethodGet && r.URL.Path == "/api/image-gallery/4":
			wave4aReply(w, map[string]any{"id": 4, "name": "I", "url": "u", "type": "drawio",
				"thumbs": map[string]any{"gallery": "g"}, "content": map[string]any{"url": "c"}})
		case r.Method == http.MethodPut && r.URL.Path == "/api/image-gallery/4":
			if body := wave4aBody(t, r); body["name"] != "new" {
				t.Errorf("image update body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 4, "name": "new", "url": "u", "type": "drawio"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/image-gallery/4":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "bookstack_images_list", map[string]any{"count": 3, "offset": 2})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["total"] != float64(3) || object["next_offset"] != nil || object["has_more"] != false {
		t.Errorf("images=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_image_get", map[string]any{"image_id": 4})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["thumbs"].(map[string]any)["gallery"] != "g" || object["content"].(map[string]any)["url"] != "c" {
		t.Errorf("image get=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_image_update", map[string]any{"image_id": 4, "name": "new"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["updated"] != true {
		t.Errorf("image update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_image_update",
		map[string]any{"image_id": 4, "name": strings.Repeat("x", 181)})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "ValueError: name exceeds 180 characters.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_image_delete", map[string]any{"image_id": 4})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["deleted"] != true {
		t.Errorf("image delete=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_image_transfer_info_get", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	upload := object["upload"].(map[string]any)
	if object["endpoint"] != "/mcp/knowledge/transfer/bookstack/image" || upload["max_upload_bytes"] != float64(33554432) ||
		upload["available"] != true || object["download"].(map[string]any)["available"] != false {
		t.Errorf("image transfer info=%v", object)
	}
	types := upload["content_types"].([]any)
	if len(types) != 5 || types[0] != "image/jpeg" {
		t.Errorf("content types=%v", types)
	}
}

func TestBookstackAttachments(t *testing.T) {
	base64Content := base64.StdEncoding.EncodeToString([]byte("hello attachment"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/attachments/1":
			wave4aReply(w, map[string]any{"id": 1, "name": "Link", "extension": "", "uploaded_to": 5,
				"external": true, "updated_at": "t", "content": "https://example.com/x", "links": map[string]any{"html": "h"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/attachments/2":
			wave4aReply(w, map[string]any{"id": 2, "name": "File", "extension": "pdf", "uploaded_to": 5,
				"external": false, "updated_at": "t", "content": base64Content})
		case r.Method == http.MethodPost && r.URL.Path == "/api/attachments":
			body := wave4aBody(t, r)
			if body["name"] != "A" || body["uploaded_to"] != float64(5) || body["link"] != "https://example.com/y" {
				t.Errorf("attachment create body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 3, "name": "A", "extension": "", "uploaded_to": 5, "external": true})
		case r.Method == http.MethodPut && r.URL.Path == "/api/attachments/3":
			body := wave4aBody(t, r)
			if body["name"] != "B" {
				t.Errorf("attachment update body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 3, "name": "B", "external": true})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/attachments/3":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "bookstack_attachment_get", map[string]any{"attachment_id": 1})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["external"] != true || object["link"] != "https://example.com/x" || object["file_content"] != nil {
		t.Errorf("link attachment=%v", object)
	}
	if object["links"].(map[string]any)["html"] != "h" {
		t.Errorf("links=%v", object["links"])
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_attachment_get", map[string]any{"attachment_id": 2})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["external"] != nil || object["link"] != nil {
		t.Errorf("file attachment external=%v link=%v", object["external"], object["link"])
	}
	if !strings.Contains(object["file_content"].(string), "bookstack/attachment") {
		t.Errorf("file_content=%v", object["file_content"])
	}
	if strings.Contains(text, "aGVsbG8") || strings.Contains(text, "hello attachment") {
		t.Errorf("file content leaked: %s", text)
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_attachment_create",
		map[string]any{"name": "A", "uploaded_to": 5, "link": "https://example.com/y"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["created"] != true {
		t.Errorf("attachment create=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_attachment_create",
		map[string]any{"name": "A", "uploaded_to": 5, "link": " "})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "link is required; upload file attachments through the bookstack/attachment transfer kind instead.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_attachment_create",
		map[string]any{"name": "A", "uploaded_to": 5, "link": "ftp://example.com/y"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "ValueError: link must be an absolute http(s) URL.")

	text, err = wave4aCall(t, cat, ctx, "bookstack_attachment_update", map[string]any{"attachment_id": 3})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Provide at least one field to update.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_attachment_update", map[string]any{"attachment_id": 3, "link": ""})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "ValueError: link must not be empty when provided.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_attachment_update", map[string]any{"attachment_id": 3, "name": "B"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["updated"] != true {
		t.Errorf("attachment update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_attachment_delete", map[string]any{"attachment_id": 3})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["deleted"] != true {
		t.Errorf("attachment delete=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "bookstack_attachment_transfer_info_get", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	upload := object["upload"].(map[string]any)
	if object["endpoint"] != "/mcp/knowledge/transfer/bookstack/attachment" ||
		upload["max_upload_bytes"] != float64(67108864) || object["download"].(map[string]any)["available"] != true {
		t.Errorf("attachment transfer info=%v", object)
	}
}

func TestBookstackShelves(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/shelves":
			wave4aReply(w, map[string]any{"data": []any{
				map[string]any{"id": 1, "name": "S", "slug": "s", "description": "d", "updated_at": "t"},
			}, "total": 1})
		case r.Method == http.MethodGet && r.URL.Path == "/api/shelves/2":
			wave4aReply(w, map[string]any{"id": 2, "name": "S2", "slug": "s2",
				"books": []any{
					map[string]any{"id": 1, "name": "B1", "slug": "b1"},
					map[string]any{"id": 2, "name": "B2", "slug": "b2"},
					map[string]any{"id": 3, "name": "B3", "slug": "b3"},
				}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/shelves":
			body := wave4aBody(t, r)
			books := body["books"].([]any)
			if len(books) != 2 || books[0] != float64(3) || books[1] != float64(1) {
				t.Errorf("shelf create books=%v", books)
			}
			wave4aReply(w, map[string]any{"id": 4, "name": "S4", "slug": "s4"})
		case r.Method == http.MethodPut && r.URL.Path == "/api/shelves/4":
			body := wave4aBody(t, r)
			books, ok := body["books"].([]any)
			if !ok || len(books) != 0 {
				t.Errorf("shelf update books=%v", body["books"])
			}
			wave4aReply(w, map[string]any{"id": 4, "name": "S4", "slug": "s4"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/shelves/4":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "bookstack_shelves_list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["count"] != float64(1) {
		t.Errorf("shelves=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_shelf_get", map[string]any{"shelf_id": 2})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["book_count"] != float64(3) || len(object["books"].([]any)) != 3 {
		t.Errorf("shelf get=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_shelf_create",
		map[string]any{"name": "S4", "books": []any{3, 1}})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["created"] != true {
		t.Errorf("shelf create=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_shelf_create", map[string]any{"name": "S", "books": []any{0}})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "ValueError: books entry must be a positive integer.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_shelf_update", map[string]any{"shelf_id": 4, "books": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["updated"] != true {
		t.Errorf("shelf update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_shelf_delete", map[string]any{"shelf_id": 4})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["deleted"] != true {
		t.Errorf("shelf delete=%v", object)
	}
}

func TestBookstackExports(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/books/1/export/markdown" {
			w.Header().Set("Content-Type", "text/markdown")
			_, _ = w.Write([]byte(strings.Repeat("x", 1200)))
			return
		}
		if r.URL.Path == "/api/books/404/export/markdown" {
			http.Error(w, "missing", http.StatusNotFound)
			return
		}
		t.Errorf("unexpected path %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	cfg := wave4aConfig(srv.URL)
	cfg.Server.DefaultMaxChars = 1000
	cat := wave4aCatalog(cfg, srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "bookstack_book_export_get", map[string]any{"book_id": 1})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["total_chars"] != float64(1200) || object["returned"] != float64(500) ||
		object["has_more"] != true || object["next_offset"] != float64(500) || len(object["text"].(string)) != 500 {
		t.Errorf("export=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_book_export_get", map[string]any{"book_id": 1, "offset": 1200})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["returned"] != float64(0) || object["has_more"] != false || object["next_offset"] != nil {
		t.Errorf("export end=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "bookstack_book_export_get", map[string]any{"book_id": 1, "format": "pdf"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error exporting BookStack book: ValueError: format must be one of: markdown, plaintext.")
	text, err = wave4aCall(t, cat, ctx, "bookstack_book_export_get", map[string]any{"book_id": 404})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error exporting BookStack book: HTTPStatusError: HTTP 404")

	text, err = wave4aCall(t, cat, ctx, "bookstack_export_transfer_info_get", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["endpoint"] != "/mcp/knowledge/transfer/bookstack/export" ||
		object["upload"].(map[string]any)["available"] != false ||
		object["download"].(map[string]any)["available"] != true {
		t.Errorf("export transfer info=%v", object)
	}
}

// ---------------------------------------------------------------------------
// Forgejo
// ---------------------------------------------------------------------------

func TestForgejoEnablementAndAdmin(t *testing.T) {
	if got := RegisterForgejo(catalog.NewCatalog(), wave4aConfig(""), nil, nil); got.Len() != 0 {
		t.Fatal("registered without base_url")
	}
	cfg := wave4aConfig("")
	cfg.Services["forgejo"] = map[string]any{"base_url": "http://example.invalid"}
	delete(cfg.Users, "alice@example.com")
	if got := RegisterForgejo(catalog.NewCatalog(), cfg, nil, nil); got.Len() != 0 {
		t.Fatal("registered without credentials")
	}

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if got := r.Header.Get("Authorization"); got != "token alice-forgejo" {
			t.Errorf("authorization=%q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("accept=%q", got)
		}
		w.Header().Set("X-Total-Count", "0")
		wave4aReply(w, []any{})
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())

	text, err := wave4aCall(t, cat, wave4aUser("alice@example.com"), "forgejo_repos_list", map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "Admin role") {
		t.Fatalf("non-admin error: %v", err)
	}
	if text != "" {
		t.Fatalf("non-admin result=%q", text)
	}
	if _, err := wave4aCall(t, cat, wave4aUser("alice@example.com"), "forgejo_release_transfer_info_get", map[string]any{}); err == nil ||
		!strings.Contains(err.Error(), "Admin role") {
		t.Fatalf("non-admin transfer info error: %v", err)
	}
	if _, err := wave4aCall(t, cat, wave4aAdmin("bob@example.com"), "forgejo_repos_list", map[string]any{}); err == nil ||
		!strings.Contains(err.Error(), "Forgejo is not configured for user bob@example.com.") {
		t.Fatalf("missing credential error: %v", err)
	}
	if requests.Load() != 0 {
		t.Fatal("unauthorized requests reached upstream")
	}
	text, err = wave4aCall(t, cat, wave4aAdmin("alice@example.com"), "forgejo_repos_list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["count"] != float64(0) || object["has_more"] != false {
		t.Errorf("repos=%v", object)
	}
}

func TestForgejoReposPaging(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/v1/user/repos" || q.Get("limit") != "2" || q.Get("page") != "1" {
			t.Errorf("repos request %s %v", r.URL.Path, q)
		}
		w.Header().Set("X-Total-Count", "5")
		wave4aReply(w, []any{
			map[string]any{"full_name": "a/r1", "private": true, "description": "d", "default_branch": "main", "updated_at": "t", "open_issues_count": 2},
			map[string]any{"full_name": "a/r2", "private": false},
		})
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	text, err := wave4aCall(t, cat, wave4aAdmin("alice@example.com"), "forgejo_repos_list", map[string]any{"limit": 2, "page": 1})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["count"] != float64(2) || object["total"] != float64(5) || object["has_more"] != true || object["next_page"] != float64(2) {
		t.Errorf("repos=%v", object)
	}

	// Link rel=next without a total count.
	linkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<http://example.invalid/api/v1/user/repos?page=3&limit=2>; rel="next", <http://example.invalid/api/v1/user/repos?page=9>; rel="last"`)
		wave4aReply(w, []any{map[string]any{"full_name": "a/r"}})
	}))
	defer linkSrv.Close()
	linkCat := wave4aCatalog(wave4aConfig(linkSrv.URL), linkSrv.Client())
	text, err = wave4aCall(t, linkCat, wave4aAdmin("alice@example.com"), "forgejo_repos_list", map[string]any{"limit": 2, "page": 2})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["total"] != nil || object["has_more"] != true || object["next_page"] != float64(3) {
		t.Errorf("link paging=%v", object)
	}

	// A full page without headers needs one more request to establish EOF.
	fullSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wave4aReply(w, []any{map[string]any{"full_name": "a/r1"}, map[string]any{"full_name": "a/r2"}})
	}))
	defer fullSrv.Close()
	fullCat := wave4aCatalog(wave4aConfig(fullSrv.URL), fullSrv.Client())
	text, err = wave4aCall(t, fullCat, wave4aAdmin("alice@example.com"), "forgejo_repos_list", map[string]any{"limit": 2, "page": 3})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["has_more"] != nil || object["next_page"] != float64(4) {
		t.Errorf("full page paging=%v", object)
	}
}

func TestForgejoRepoWrites(t *testing.T) {
	var seen atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Add(1)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r":
			wave4aReply(w, map[string]any{"id": 1, "full_name": "o/r", "private": true, "description": "d",
				"default_branch": "main", "html_url": "h", "open_issues_count": 3})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/user/repos":
			body := wave4aBody(t, r)
			if body["name"] != "newrepo" || body["description"] != "d" || body["private"] != true || body["auto_init"] != false {
				t.Errorf("repo create body=%v", body)
			}
			if _, ok := body["default_branch"]; ok {
				t.Errorf("empty default_branch sent: %v", body)
			}
			wave4aReply(w, map[string]any{"id": 2, "full_name": "o/newrepo"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/user/repos-conflict":
			w.WriteHeader(http.StatusConflict)
			wave4aReply(w, map[string]any{"message": "name exists"})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/o/r":
			body := wave4aBody(t, r)
			if body["description"] != "" || body["private"] != false || body["archived"] != true || body["default_branch"] != "dev" {
				t.Errorf("repo update body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 1, "full_name": "o/r"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/repos/o/r":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "forgejo_repo_get", map[string]any{"owner": "o", "repo": "r"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["full_name"] != "o/r" || object["open_issues_count"] != float64(3) {
		t.Errorf("repo get=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_repo_create",
		map[string]any{"name": " newrepo ", "description": "d", "private": true, "auto_init": false})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["id"] != float64(2) {
		t.Errorf("repo create=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_repo_create",
		map[string]any{"name": "a/b"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error creating Forgejo repo: name must not contain path separators")
	text, err = wave4aCall(t, cat, ctx, "forgejo_repo_update", map[string]any{"owner": "o", "repo": "r"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error editing Forgejo repo: at least one field to update is required")
	text, err = wave4aCall(t, cat, ctx, "forgejo_repo_update",
		map[string]any{"owner": "o", "repo": "r", "description": "", "private": false, "archived": true, "default_branch": "dev"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["id"] != float64(1) {
		t.Errorf("repo update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_repo_delete", map[string]any{"owner": " o ", "repo": " r "})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["repo"] != "o/r" || object["deleted"] != true {
		t.Errorf("repo delete=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_repo_get", map[string]any{"owner": "a/b", "repo": "r"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error reading Forgejo repo: owner must be a single path-safe segment")

	// Conflict and redirect refusals use the Python RuntimeError messages.
	conflict := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		wave4aReply(w, map[string]any{"message": "name exists"})
	}))
	defer conflict.Close()
	conflictCat := wave4aCatalog(wave4aConfig(conflict.URL), conflict.Client())
	text, err = wave4aCall(t, conflictCat, ctx, "forgejo_repo_create", map[string]any{"name": "x"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error creating Forgejo repo: RuntimeError: HTTP 409 conflict: name exists")

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirect.Close()
	redirectCat := wave4aCatalog(wave4aConfig(redirect.URL), redirect.Client())
	text, err = wave4aCall(t, redirectCat, ctx, "forgejo_repo_create", map[string]any{"name": "x"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "RuntimeError: HTTP 302 redirect refused")
	if seen.Load() == 0 {
		t.Fatal("expected requests")
	}
}

func TestForgejoIssuesAndComments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/issues":
			q := r.URL.Query()
			if q.Get("state") != "all" || q.Get("limit") != "30" || q.Get("page") != "2" {
				t.Errorf("issues query=%v", q)
			}
			w.Header().Set("X-Total-Count", "2")
			wave4aReply(w, []any{
				map[string]any{"number": 1, "title": "I", "state": "open", "pull_request": map[string]any{}, "updated_at": "t"},
				map[string]any{"number": 2, "title": "J", "state": "closed", "updated_at": "t"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/issues/1":
			wave4aReply(w, map[string]any{"id": 11, "number": 1, "title": "I", "state": "open", "body": "b", "html_url": "h", "pull_request": map[string]any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/issues":
			body := wave4aBody(t, r)
			if body["title"] != "New" || body["body"] != "body" {
				t.Errorf("issue create body=%v", body)
			}
			labels := body["labels"].([]any)
			if len(labels) != 2 || labels[0] != float64(1) || labels[1] != float64(2) {
				t.Errorf("issue labels=%v", labels)
			}
			wave4aReply(w, map[string]any{"id": 12, "number": 3, "title": "New", "state": "open"})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/o/r/issues/3":
			body := wave4aBody(t, r)
			if body["state"] != "closed" || body["title"] != "T" {
				t.Errorf("issue update body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 12, "title": "T", "state": "closed"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/repos/o/r/issues/3":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/issues/1/comments":
			if body := wave4aBody(t, r); body["body"] != "comment" {
				t.Errorf("comment create body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 21, "body": "comment", "html_url": "h"})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/o/r/issues/comments/21":
			if body := wave4aBody(t, r); body["body"] != "edited" {
				t.Errorf("comment update body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 21, "body": "edited"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/repos/o/r/issues/comments/21":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "forgejo_issues_list",
		map[string]any{"owner": "o", "repo": "r", "state": "all", "limit": 100, "page": 2})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	issues := object["issues"].([]any)
	if issues[0].(map[string]any)["is_pr"] != true || issues[1].(map[string]any)["is_pr"] != false {
		t.Errorf("issues=%v", issues)
	}
	if object["total"] != float64(2) || object["has_more"] != false {
		t.Errorf("issue paging=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_issues_list", map[string]any{"owner": "o", "repo": "r", "state": "nope"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error listing Forgejo issues: state must be open, closed, or all")

	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_get", map[string]any{"owner": "o", "repo": "r", "index": 1})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["is_pr"] != true || object["number"] != float64(1) {
		t.Errorf("issue get=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_create",
		map[string]any{"owner": "o", "repo": "r", "title": " New ", "body": "body", "labels": []any{1, 2}})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["number"] != float64(3) {
		t.Errorf("issue create=%v", object)
	}
	tooMany := make([]any, 21)
	for index := range tooMany {
		tooMany[index] = index + 1
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_create",
		map[string]any{"owner": "o", "repo": "r", "title": "T", "labels": tooMany})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "labels must contain at most 20 ids")

	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_update",
		map[string]any{"owner": "o", "repo": "r", "index": 3, "title": "T", "state": "CLOSED"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["number"] != float64(3) {
		t.Errorf("issue update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_update", map[string]any{"owner": "o", "repo": "r", "index": 3})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "at least one field to update is required")
	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_delete", map[string]any{"owner": "o", "repo": "r", "index": 3})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["index"] != float64(3) || object["deleted"] != true {
		t.Errorf("issue delete=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_comment_create",
		map[string]any{"owner": "o", "repo": "r", "index": 1, "body": "comment"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["id"] != float64(21) {
		t.Errorf("comment create=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_comment_create",
		map[string]any{"owner": "o", "repo": "r", "index": 1, "body": " "})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error creating Forgejo issue comment: body is required")
	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_comment_update",
		map[string]any{"owner": "o", "repo": "r", "comment_id": 21, "body": "edited"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["id"] != float64(21) {
		t.Errorf("comment update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_comment_delete",
		map[string]any{"owner": "o", "repo": "r", "comment_id": 21})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["deleted"] != true || object["id"] != float64(21) {
		t.Errorf("comment delete=%v", object)
	}
}

func TestForgejoFiles(t *testing.T) {
	content := base64.StdEncoding.EncodeToString([]byte("hello file"))
	var createBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/contents/src/main.go":
			if r.URL.Query().Get("ref") != "dev" {
				t.Errorf("ref=%v", r.URL.Query())
			}
			wave4aReply(w, map[string]any{"name": "main.go", "path": "src/main.go", "sha": "abc", "size": 10,
				"type": "file", "html_url": "h", "encoding": "base64", "content": content})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/contents/dir":
			wave4aReply(w, []any{
				map[string]any{"name": "a", "path": "dir/a", "type": "file", "size": 3, "sha": "s1"},
				map[string]any{"name": "b", "path": "dir/b", "type": "dir", "size": 0, "sha": "s2"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/contents/src/new.go":
			createBody = wave4aBody(t, r)
			wave4aReply(w, map[string]any{
				"content": map[string]any{"path": "src/new.go", "sha": "def", "html_url": "h"},
				"commit":  map[string]any{"sha": "commit1"},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/repos/o/r/contents/src/new.go":
			body := wave4aBody(t, r)
			if body["sha"] != "oldsha" {
				t.Errorf("file update body=%v", body)
			}
			wave4aReply(w, map[string]any{"content": map[string]any{"path": "src/new.go", "sha": "newsha"}})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/repos/o/r/contents/src/new.go":
			body := wave4aBody(t, r)
			if body["sha"] != "oldsha" || body["message"] != "remove" {
				t.Errorf("file delete body=%v", body)
			}
			wave4aReply(w, map[string]any{})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "forgejo_file_get",
		map[string]any{"owner": "o", "repo": "r", "path": "/src/main.go", "ref": " dev "})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	if object["content"] != "hello file" || object["sha"] != "abc" {
		t.Errorf("file get=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_file_get", map[string]any{"owner": "o", "repo": "r", "path": "dir"})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["count"] != float64(2) || object["path"] != "dir" {
		t.Errorf("dir get=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_file_get", map[string]any{"owner": "o", "repo": "r", "path": "../x"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error reading Forgejo file: path must not contain empty, '.' or '..' segments")

	text, err = wave4aCall(t, cat, ctx, "forgejo_file_create",
		map[string]any{"owner": "o", "repo": "r", "path": "src/new.go", "content": "package main", "message": "add", "branch": " dev "})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["commit_sha"] != "commit1" {
		t.Errorf("file create=%v", object)
	}
	if createBody["content"] != base64.StdEncoding.EncodeToString([]byte("package main")) ||
		createBody["message"] != "add" || createBody["branch"] != "dev" {
		t.Errorf("file create body=%v", createBody)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_file_create",
		map[string]any{"owner": "o", "repo": "r", "path": "src/new.go", "content": strings.Repeat("x", 100001), "message": "add"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error creating Forgejo file: content must be at most 100000 bytes")

	text, err = wave4aCall(t, cat, ctx, "forgejo_file_update",
		map[string]any{"owner": "o", "repo": "r", "path": "src/new.go", "content": "x", "message": "update"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error updating Forgejo file: sha is required")
	text, err = wave4aCall(t, cat, ctx, "forgejo_file_update",
		map[string]any{"owner": "o", "repo": "r", "path": "src/new.go", "content": "x", "message": "update", "sha": "oldsha"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["sha"] != "newsha" {
		t.Errorf("file update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_file_delete",
		map[string]any{"owner": "o", "repo": "r", "path": "src/new.go", "message": "remove", "sha": "oldsha"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["path"] != "src/new.go" || object["deleted"] != true {
		t.Errorf("file delete=%v", object)
	}
}

func TestForgejoCommitsAndRepoReads(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/o/r/commits":
			q := r.URL.Query()
			if q.Get("limit") != "25" || q.Get("page") != "2" {
				t.Errorf("commit query=%v", q)
			}
			wave4aReply(w, []any{
				map[string]any{"sha": "abc", "commit": map[string]any{"message": "first line\nsecond line", "committer": map[string]any{"date": "2026-01-01"}}},
				map[string]any{"commit": map[string]any{"message": ""}},
			})
		case "/api/v1/repos/o/r/branches":
			q := r.URL.Query()
			if q.Get("page") != "1" || q.Get("limit") != "30" {
				t.Errorf("branch query=%v", q)
			}
			wave4aReply(w, map[string]any{"branches": []any{map[string]any{"name": "main"}}, "total_count": 1})
		case "/api/v1/repos/o/r/git/trees/abc def":
			q := r.URL.Query()
			if q.Get("recursive") != "true" || q.Get("per_page") != "50" || q.Get("page") != "1" {
				t.Errorf("tree query=%v", q)
			}
			wave4aReply(w, map[string]any{"tree": []any{map[string]any{"path": "a", "type": "blob", "sha": "s"}}, "truncated": true})
		case "/api/v1/repos/o/r/actions/runs/5":
			wave4aReply(w, map[string]any{"id": 5, "status": "success", "conclusion": "success"})
		case "/api/v1/repos/o/r/actions/runs/5/jobs":
			wave4aReply(w, map[string]any{"jobs": []any{map[string]any{"id": 1, "status": "success"}}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "forgejo_commits_list", map[string]any{"owner": "o", "repo": "r", "limit": 100, "page": 2})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	commits := object["commits"].([]any)
	first := commits[0].(map[string]any)
	second := commits[1].(map[string]any)
	if first["sha"] != "abc" || first["message"] != "first line" || first["date"] != "2026-01-01" {
		t.Errorf("commit=%v", first)
	}
	if second["sha"] != "" || second["message"] != "" {
		t.Errorf("commit 2=%v", second)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_branches_list", map[string]any{"owner": "o", "repo": "r"})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	branches := object["branches"].([]any)
	if len(branches) != 1 || object["total"] != float64(1) || object["repo"] != "o/r" {
		t.Errorf("branches=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_tree_entries_list",
		map[string]any{"owner": "o", "repo": "r", "sha": "abc def", "recursive": true})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["truncated"] != true || object["count"] != float64(1) {
		t.Errorf("tree=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_actions_run_get", map[string]any{"owner": "o", "repo": "r", "run_id": 5})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["status"] != "success" {
		t.Errorf("run=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_actions_run_jobs_list", map[string]any{"owner": "o", "repo": "r", "run_id": 5})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["count"] != float64(1) {
		t.Errorf("jobs=%v", object)
	}
	if _, err := wave4aCall(t, cat, ctx, "forgejo_actions_run_get", map[string]any{"owner": "o", "repo": "r", "run_id": 0}); err == nil ||
		!strings.Contains(err.Error(), "run_id must be between 1 and") {
		t.Fatalf("run_id validation: %v", err)
	}
}

func TestForgejoPulls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/pulls":
			q := r.URL.Query()
			if q.Get("state") != "open" || q.Get("limit") != "30" {
				t.Errorf("pulls query=%v", q)
			}
			wave4aReply(w, []any{map[string]any{"number": 1, "title": "PR", "state": "open", "body": "secret body"}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/pulls/1":
			wave4aReply(w, map[string]any{
				"number": 1, "title": "PR", "state": "open", "body": "b", "draft": false, "merged": false,
				"mergeable": true, "head": map[string]any{"ref": "feature"}, "base": map[string]any{"ref": "main"},
				"user": map[string]any{"login": "alice"}, "assignees": []any{map[string]any{"login": "bob"}},
				"labels": []any{map[string]any{"name": "bug"}}, "milestone": map[string]any{"title": "v1"},
				"changed_files": 2, "html_url": "h", "created_at": "c", "updated_at": "u",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/pulls":
			body := wave4aBody(t, r)
			if body["title"] != "New PR" || body["head"] != "feature" || body["base"] != "main" {
				t.Errorf("pull create body=%v", body)
			}
			assignees := body["assignees"].([]any)
			labels := body["labels"].([]any)
			if len(assignees) != 1 || assignees[0] != "bob" || len(labels) != 1 || labels[0] != float64(2) || body["milestone"] != float64(3) {
				t.Errorf("pull create meta=%v", body)
			}
			wave4aReply(w, map[string]any{"number": 2, "title": "New PR", "state": "open"})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/o/r/pulls/2":
			body := wave4aBody(t, r)
			labels, ok := body["labels"].([]any)
			if !ok || len(labels) != 0 {
				t.Errorf("pull update labels=%v", body["labels"])
			}
			wave4aReply(w, map[string]any{"number": 2, "title": "PR"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/pulls/2/files":
			wave4aReply(w, []any{map[string]any{"filename": "a.go", "status": "modified", "additions": 1}})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/pulls/2.diff":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(strings.Repeat("d", 1000)))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/pulls/2/merge":
			body := wave4aBody(t, r)
			if body["Do"] != "squash" || body["delete_branch_after_merge"] != true || body["MergeTitleField"] != "Title" {
				t.Errorf("merge body=%v", body)
			}
			wave4aReply(w, map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/pulls/2/reviews":
			wave4aReply(w, []any{map[string]any{"id": 9, "state": "APPROVED", "user": map[string]any{"login": "bob"}}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/pulls/2/reviews":
			body := wave4aBody(t, r)
			if body["event"] != "APPROVED" || body["body"] != "lgtm" || body["commit_id"] != "abc" {
				t.Errorf("review body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 10, "state": "APPROVED"})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cfg := wave4aConfig(srv.URL)
	cfg.Server.DefaultMaxChars = 1000
	cat := wave4aCatalog(cfg, srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "forgejo_pulls_list", map[string]any{"owner": "o", "repo": "r", "limit": 100})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	pulls := object["pull_requests"].([]any)
	if len(pulls) != 1 || pulls[0].(map[string]any)["body"] != nil || pulls[0].(map[string]any)["number"] != float64(1) {
		t.Errorf("pulls=%v", pulls)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_pulls_list", map[string]any{"owner": "o", "repo": "r", "state": "merged"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error listing Forgejo pull requests: state must be open, closed, or all")

	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_get", map[string]any{"owner": "o", "repo": "r", "index": 1})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["head_ref"] != "feature" || object["base_ref"] != "main" || object["user"] != "alice" ||
		object["milestone"] != "v1" || len(object["labels"].([]any)) != 1 {
		t.Errorf("pull get=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_create",
		map[string]any{"owner": "o", "repo": "r", "title": " New PR ", "head": "feature", "base": "main",
			"assignees": []any{"bob"}, "labels": []any{2}, "milestone": 3})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["number"] != float64(2) {
		t.Errorf("pull create=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_update",
		map[string]any{"owner": "o", "repo": "r", "index": 2, "labels": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["number"] != float64(2) {
		t.Errorf("pull update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_update", map[string]any{"owner": "o", "repo": "r", "index": 2})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error editing Forgejo pull request: at least one field to update is required")

	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_files_list", map[string]any{"owner": "o", "repo": "r", "index": 2})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	files := object["files"].([]any)
	if len(files) != 1 || files[0].(map[string]any)["filename"] != "a.go" {
		t.Errorf("files=%v", files)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_files_list", map[string]any{"owner": "o", "repo": "r", "index": 0})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error listing Forgejo pull request files: index must be between 1 and")

	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_diff_get", map[string]any{"owner": "o", "repo": "r", "index": 2})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["chunk_chars"] != float64(200) || object["total_chars"] != float64(1000) ||
		object["has_more"] != true || object["next_offset"] != float64(200) {
		t.Errorf("diff=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_merge", map[string]any{"owner": "o", "repo": "r", "index": 2, "do": "octopus"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error merging Forgejo pull request: do must be one of merge, rebase, rebase-merge, squash, fast-forward-only, manually-merged")
	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_merge",
		map[string]any{"owner": "o", "repo": "r", "index": 2, "do": "squash", "merge_title_field": "Title", "delete_branch_after_merge": true})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["merged"] != true || object["do"] != "squash" {
		t.Errorf("merge=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_reviews_list", map[string]any{"owner": "o", "repo": "r", "index": 2})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	reviews := object["reviews"].([]any)
	if len(reviews) != 1 || reviews[0].(map[string]any)["user"] != "bob" {
		t.Errorf("reviews=%v", reviews)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_review_create",
		map[string]any{"owner": "o", "repo": "r", "index": 2, "event": " approved ", "body": "lgtm", "commit_id": "abc"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["id"] != float64(10) {
		t.Errorf("review create=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_pull_review_create",
		map[string]any{"owner": "o", "repo": "r", "index": 2, "event": "lgtm"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "event must be one of APPROVED, REQUEST_CHANGES, COMMENT, PENDING")
}

func TestForgejoLabelsAndMilestones(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/labels":
			body := wave4aBody(t, r)
			if body["name"] != "bug" || body["color"] != "#00AABB" || body["exclusive"] != true {
				t.Errorf("label create body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 5, "name": "bug", "color": "#00AABB"})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/o/r/labels/5":
			if body := wave4aBody(t, r); body["name"] != "defect" {
				t.Errorf("label update body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 5, "name": "defect"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/repos/o/r/labels/5":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/issues/7/labels":
			wave4aReply(w, []any{map[string]any{"id": 5, "name": "bug"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/issues/7/labels":
			if body := wave4aBody(t, r); len(body["labels"].([]any)) != 2 {
				t.Errorf("issue label add body=%v", body)
			}
			wave4aReply(w, []any{map[string]any{"id": 5, "name": "bug"}, map[string]any{"id": 6, "name": "ui"}})
		case r.Method == http.MethodPut && r.URL.Path == "/api/v1/repos/o/r/issues/7/labels":
			if body := wave4aBody(t, r); len(body["labels"].([]any)) != 1 {
				t.Errorf("issue label replace body=%v", body)
			}
			wave4aReply(w, []any{map[string]any{"id": 6, "name": "ui"}})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/repos/o/r/issues/7/labels/6":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/milestones":
			if q := r.URL.Query(); q.Get("state") != "all" {
				t.Errorf("milestone query=%v", q)
			}
			wave4aReply(w, []any{map[string]any{"id": 8, "title": "v1", "state": "open"}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/milestones":
			body := wave4aBody(t, r)
			if body["title"] != "v2" || body["due_on"] != "2026-12-31T00:00:00Z" || body["state"] != "closed" {
				t.Errorf("milestone create body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 9, "title": "v2"})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/milestones/8":
			wave4aReply(w, map[string]any{"id": 8, "title": "v1", "state": "open"})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/o/r/milestones/9":
			if body := wave4aBody(t, r); body["state"] != "closed" {
				t.Errorf("milestone update body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 9, "title": "v2", "state": "closed"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/repos/o/r/milestones/9":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cat := wave4aCatalog(wave4aConfig(srv.URL), srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "forgejo_label_create",
		map[string]any{"owner": "o", "repo": "r", "name": "bug", "color": "#00AABB", "exclusive": true})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["id"] != float64(5) {
		t.Errorf("label create=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_label_create",
		map[string]any{"owner": "o", "repo": "r", "name": "bug", "color": "#12345"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "color must be a six-digit hex value, e.g. #00aabb")
	text, err = wave4aCall(t, cat, ctx, "forgejo_label_update",
		map[string]any{"owner": "o", "repo": "r", "label_id": 5, "name": "defect"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["id"] != float64(5) {
		t.Errorf("label update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_label_delete", map[string]any{"owner": "o", "repo": "r", "label_id": 5})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["deleted"] != true {
		t.Errorf("label delete=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_labels_list", map[string]any{"owner": "o", "repo": "r", "index": 7})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["count"] != float64(1) {
		t.Errorf("issue labels=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_label_add",
		map[string]any{"owner": "o", "repo": "r", "index": 7, "labels": []any{5, 6}})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["count"] != float64(2) {
		t.Errorf("issue label add=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_labels_replace",
		map[string]any{"owner": "o", "repo": "r", "index": 7, "labels": []any{6}})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["count"] != float64(1) {
		t.Errorf("issue label replace=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_issue_label_remove",
		map[string]any{"owner": "o", "repo": "r", "index": 7, "label_id": 6})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["label_id"] != float64(6) || object["deleted"] != true {
		t.Errorf("issue label remove=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "forgejo_milestones_list",
		map[string]any{"owner": "o", "repo": "r", "state": "all"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["count"] != float64(1) {
		t.Errorf("milestones=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_milestones_list",
		map[string]any{"owner": "o", "repo": "r", "state": "merged"})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error listing Forgejo milestones: state must be open, closed, or all")
	text, err = wave4aCall(t, cat, ctx, "forgejo_milestone_create",
		map[string]any{"owner": "o", "repo": "r", "title": "v2", "due_on": "2026-12-31T00:00:00Z", "state": "CLOSED"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["id"] != float64(9) {
		t.Errorf("milestone create=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_milestone_update",
		map[string]any{"owner": "o", "repo": "r", "milestone_id": 9, "state": "closed"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["id"] != float64(9) {
		t.Errorf("milestone update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_milestone_update",
		map[string]any{"owner": "o", "repo": "r", "milestone_id": 9})
	if err != nil {
		t.Fatal(err)
	}
	wave4aWantContains(t, text, "Error editing Forgejo milestone: at least one field to update is required")
	text, err = wave4aCall(t, cat, ctx, "forgejo_milestone_get", map[string]any{"owner": "o", "repo": "r", "milestone_id": 8})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["title"] != "v1" {
		t.Errorf("milestone get=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_milestone_delete", map[string]any{"owner": "o", "repo": "r", "milestone_id": 9})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["deleted"] != true {
		t.Errorf("milestone delete=%v", object)
	}
}

func TestForgejoReleasesAndActions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/releases":
			body := wave4aBody(t, r)
			if body["tag_name"] != "v1" || body["name"] != "v1" || body["draft"] != false || body["prerelease"] != true {
				t.Errorf("release create body=%v", body)
			}
			if _, ok := body["target_commitish"]; ok {
				t.Errorf("empty target_commitish sent: %v", body)
			}
			wave4aReply(w, map[string]any{"id": 4, "tag_name": "v1", "name": "v1", "assets": []any{
				map[string]any{"id": 1, "name": "a.bin", "size": 10, "browser_download_url": "u"},
			}})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/o/r/releases/4":
			if body := wave4aBody(t, r); body["name"] != "Release" {
				t.Errorf("release update body=%v", body)
			}
			wave4aReply(w, map[string]any{"id": 4, "name": "Release"})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/repos/o/r/releases/4":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/actions/jobs/6/logs":
			_, _ = w.Write([]byte(strings.Repeat("l", 500)))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/actions/jobs/6/rerun":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cfg := wave4aConfig(srv.URL)
	cfg.Server.DefaultMaxChars = 1000
	cat := wave4aCatalog(cfg, srv.Client())
	ctx := wave4aAdmin("alice@example.com")

	text, err := wave4aCall(t, cat, ctx, "forgejo_release_create",
		map[string]any{"owner": "o", "repo": "r", "tag_name": " v1 ", "prerelease": true})
	if err != nil {
		t.Fatal(err)
	}
	object := wave4aJSON(t, text)
	release := object["release"].(map[string]any)
	assets := release["assets"].([]any)
	if object["id"] != float64(4) || len(assets) != 1 || assets[0].(map[string]any)["name"] != "a.bin" {
		t.Errorf("release create=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_release_update",
		map[string]any{"owner": "o", "repo": "r", "release_id": 4, "name": "Release"})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["id"] != float64(4) {
		t.Errorf("release update=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_release_delete", map[string]any{"owner": "o", "repo": "r", "release_id": 4})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["deleted"] != true {
		t.Errorf("release delete=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "forgejo_release_transfer_info_get", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	upload := object["upload"].(map[string]any)
	if object["endpoint"] != "/mcp/ops/transfer/forgejo/release_asset" ||
		upload["max_upload_bytes"] != float64(536870912) || upload["available"] != true ||
		object["download"].(map[string]any)["available"] != false {
		t.Errorf("release transfer info=%v", object)
	}

	text, err = wave4aCall(t, cat, ctx, "forgejo_actions_job_log_get",
		map[string]any{"owner": "o", "repo": "r", "job_id": 6})
	if err != nil {
		t.Fatal(err)
	}
	object = wave4aJSON(t, text)
	if object["job_id"] != float64(6) || object["chunk_chars"] != float64(200) ||
		object["total_chars"] != float64(500) || object["has_more"] != true || object["offset"] != float64(0) {
		t.Errorf("job log=%v", object)
	}
	text, err = wave4aCall(t, cat, ctx, "forgejo_actions_job_rerun",
		map[string]any{"owner": "o", "repo": "r", "job_id": 6})
	if err != nil {
		t.Fatal(err)
	}
	if object := wave4aJSON(t, text); object["rerun_started"] != true || object["job_id"] != float64(6) {
		t.Errorf("job rerun=%v", object)
	}
}
