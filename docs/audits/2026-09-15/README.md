# Incremental audit and repair

Baseline: `ea872730f921a870fa585f2ec63f4e13f501ac55`.

This is a working audit log, not a declaration that every issue is fixed. The scope includes correctness, CLI behavior, data compatibility, safety, structure, duplication, performance, documentation, and tests. Live commands are read-only; mutation reproductions use temporary fixtures. The installed `ai` executable has not been replaced.

## First repair batch

- MCP: reject malformed/non-object config before writing any target; preserve unknown server fields and large JSON integers; atomic per-file replacement; preserve existing file permissions and use 0600 for new configs; report write failures; fix enable/remove of legacy disabled servers; avoid reactivating destination-disabled servers during sync.
- Structure: split MCP serialization from management and consolidate repeated mutation loops. Split each provider by responsibility rather than retaining 900–1200-line files. Replace three directory-copy implementations with `fsutil`.
- Files: reject plugin-removal traversal names in every provider; use confined directory operations; reject directory-copy escapes, recursive destinations, symlinks in input, and special files; preserve executable permissions.
- Accounts: reject mutations addressed to providers other than Antigravity; validate profile names; use private profile file permissions. The full switch/save transaction remains a follow-up.
- Recovery: reject undecodable indices and use a SQLite snapshot backup rather than copying the main database file without its WAL. Guard protobuf length conversion against integer overflow.
- History: read Codex conversation and memory rows as JSON instead of splitting multiline data on newlines; filter workspace before applying limits; avoid short-ID slice panics.
- Transcripts: remove fixed 400/600-byte content truncation in all providers. Tool fidelity, scanner errors, pagination, and structured handoff completeness still need work.
- Selection: respect `log --last --provider`; resolve explicit handoff IDs across providers; validate provider aliases in models/limits; return JSON for empty `lasts`; avoid inventing an active Codex account when its auth file is absent.
- Other correctness: preserve case when parsing RFC3339 dates; fix minute/minutes normalization; avoid inspecting the current repository for an empty conversation workspace.
- Staticcheck: remove unused detail-width helper, redundant bitwise operation, and deprecated `strings.Title`; remove an unused account bookkeeping map.

## Verification

The original tests passed despite the reproduced defects. New regression checks cover MCP malformed input, unknown fields, integer preservation, legacy disabled-server transitions, error reporting, and validation before writes; filesystem traversal/symlink containment and executable modes; protobuf overflow; timestamp/minute parsing; invalid provider selection; empty JSON; Codex multiline rows and full message content; Claude short filenames and full message content.

Commands used: `go test -race ./...`, `go vet ./...`, release/debug builds, and Staticcheck v0.8.1. Read-only CLI smoke results are recorded in `smoke-results.json`. All 30 recorded smoke invocations exited successfully; data commands emitted valid compact JSON. Root help/version and shell completion intentionally emit text. Live Codex history now matches all six database rows, and provider-specific latest-log selection was checked.

The local `go` launcher runs inside Distrobox, which lacks `sqlite3`, so that environment skips the SQLite fixture test. The compiled Codex test binary was also run directly on the host, where both the multiline database and full-content tests passed. `make check`, race tests, debug tests, Staticcheck, and `git diff --check` passed.

A zero exit status alone is not proof of semantic correctness, especially for remaining recovery stubs.

Baseline vulnerability scan: no reachable dependency vulnerabilities. It found GO-2026-5970 in the required `golang.org/x/text` module, but not in imported vulnerable packages. The scanner selected Go 1.26.8; that result does not establish the security of the originally installed Go 1.26.0 binary.

Baseline coverage collection encountered a local missing `covdata` tool. Ordinary and race tests ran successfully. Partial baseline coverage showed CLI 3.3%, Antigravity 12.6%, MCP 61.2%, Git 79.3%, ID utilities 87.5%; Codex and Claude had no tests. These are baseline figures, not post-repair coverage.

## Antigravity transcript repair (2026-09-16)

- Fixed missing/null message content being rendered as the literal `null`. Literal user/assistant text containing `null` remains intact.
- Preserve every exported tool call and its raw JSON arguments, including multiple calls in one planner step. Separate narrative from calls so filtering tools does not remove assistant text. Arguments are available in text and JSON output without numeric rounding.
- Classify model-sourced execution steps as tool results so `log --tools` shows their output without requiring `--system`. Hide tool calls/results by default, before applying the displayed-turn limit. Calls without arguments remain visible with `--tools`.
- Tool-only planner steps no longer replace the handoff's last assistant response. Missing/invalid timestamps remain unknown instead of being fabricated as the current time.
- Regression fixtures cover the observed Antigravity schema, null versus literal text, multiple calls, structured/long content, exact JSON integers, tool/system visibility, tail limits, JSON output, and handoff response selection. Provider data is read-only; tests use temporary HOME/transcript directories.
- This does not finish transcript fidelity across all providers: scanner-error handling, malformed-record diagnostics, call/result correlation where identifiers exist, and Claude/Codex tool parsing remain follow-ups.

## Claude Desktop profile management (2026-09-27)

- Added profile save, switch, fresh, and listing for Claude Desktop in `internal/provider/claude/account.go`.
- Implemented maximum surgical precision targeting only values bound to authentication, keeping all other state intact:
  - Chromium cookies (`~/.config/Claude/Cookies`): surgical extraction and replacement of auth-only rows (`sessionKey`, `sessionKeyV3`, `sessionKeyLC`, `sessionKeyV3LC`, `__Host-ant_trusted_device`, `lastActiveOrg`, `routingHint`, `activitySessionId`), strictly preserving Cloudflare clearance (`cf_clearance`, `__cf_bm`), cookie consent preferences (`anthropic-consent-preferences`), theme, and sidebar visibility across accounts and fresh logins.
  - Electron app configuration (`~/.config/Claude/config.json`): key-level extraction and restoration of auth tokens (`lastKnownAccountUuid`, `oauth:tokenCache`, `oauth:tokenCacheV2`, `dxt:allowlist*`), preserving window geometry, zoom, locale, and UI preferences.
  - Active OAuth metadata (`~/.claude.json`): key-level merge of `oauthAccount` and `userID`, strictly preserving custom MCP servers (`mcpServers`) and project configs.
  - Device registry (`~/.config/Claude/ant-device-registry.json`): non-destructive JSON map merge so registered device tokens for multiple account UUIDs coexist.
  - Storage exclusions: `IndexedDB` (~8.1 MB offline cache) and `Session Storage` are completely excluded; `Local Storage` is untouched so drafts, prompt inputs, and side-pane UI layouts stay intact across switches.
  - Global MCP configuration (`claude_desktop_config.json`) and plugins are strictly preserved and untouched.
- Replaced broad `pkill -f` with user ownership-aware process control (`-u <uid>`) with graceful SIGINT -> SIGTERM -> SIGKILL transitions and stale lock cleanup (`SingletonLock`, `SingletonCookie`, `SingletonSocket`, `Cookies-wal`, `Cookies-journal`).
- Updated CLI (`internal/cli/account.go`) to support `-p claude`, with automatic provider resolution in `ai account switch <name>` when the profile name is unique across providers, and ambiguity detection when identical profile names exist.
- Updated `ai account list` to show all saved Claude profiles with `ACTIVE` or `AVAILABLE` status.
- Desktop shortcut creation (`~/Desktop/claude-<name>.desktop`) pointing to `ai account switch <name> -p claude`.
- Unit tests in `internal/provider/claude/account_test.go` and `internal/cli/account_test.go` test isolation, private file permissions (0700/0600), non-destructive state restoration, surgical cookie queries, and validation.

## Conversation lookup ergonomics (2026-09-27)

Found while using the CLI to locate a conversation from a half-remembered title
and a quoted phrase. Each item below cost an avoidable extra command or
published a wrong number.

- Message counts no longer report the position at which a partial scan stopped. `parseClaudeTranscript` stops reading once it has the title and workspace, and then published that stopping point (10, or the 40-line cap) as `messages_count`; a 3300-record transcript reported 10. Listing now reports `provider.CountUnknown` (-1) unless it reached the end of the file without a scanner error, `GetConversation` reports the exact record count returned by `readClaudeTurns`, and the Claude session-index path no longer invents a count of 1. Codex's listing uses the same sentinel in place of its previous 0. `ai history` and `ai lasts` render an unknown count as `-` rather than as a number.
- Search results carry the raw conversation ID. `MatchResult` gained `full_id` alongside the 8-character `entity_id`, so a consumer can address a conversation without a second resolution step. Short IDs already resolved in `ai log` and `ai conversation`; only the canonical value was missing from the output.
- `ai log` gained `--grep`, `--grep-pattern`, and `--context`/`-C`. Locating a phrase inside a 664-turn log previously meant dumping the whole transcript and filtering it outside the tool. Matching reuses `search.Matcher`, covers content, thinking, and tool names, and both text and JSON output report how many turns matched on their own.
- Title search matches every term in any order. `ai history --keyword` and the new `ai search --fuzzy` no longer require a remembered title to be a contiguous substring of the real one. When a title search finds nothing, `ai history` names `ai search` instead of printing an empty table.
- Fixed in passing: `QuickBytesMatch` lowercased the haystack but not the needle, so a case-sensitive search for text containing capitals matched nothing and skipped each transcript before its turns were read.

Regression tests cover the partial-scan count against a 137-record fixture, full IDs in search results, grep/context/regex/no-match behavior in `ai log`, out-of-order and absent-term keyword matching, the empty-result suggestion, and case-sensitive quick matching. All use temporary HOME directories and fixtures; no real conversation data is written to.

## Ingestion moved into the CLI (2026-09-27)

- `ai ingest` publishes transcripts from every provider into a Qdrant collection, replacing the separate TypeScript `ai-history-mcp` daemon, which had not ingested anything since 2026-08-30 and whose systemd unit is now renamed out of systemd's view. Rather than porting its three bespoke transcript parsers, ingestion reuses the providers already here, so it inherits their parsing and records each conversation's real workspace instead of the daemon's own working directory.
- Opt-in by environment: without `AI_INGEST_QDRANT_URL` the command explains what to set and exits successfully. Configuration lives in `~/.config/environment.d/30-ai-ingest.conf`.
- Points are payload-only. The daemon wrote a 1536-dimension zero vector on every point and queried with a full-text payload filter, never a vector search, so the embeddings it implied never existed; writing none keeps the same search behaviour without the storage. Qdrant still demands a vector field, so each point carries an empty object, and ingest refuses to write into a collection that declares real vectors.
- Point IDs derive from provider, session, step index and an ordinal within the step, leaving out the timestamp the daemon hashed in, so re-ingesting updates a turn in place instead of duplicating it whenever a timestamp reparses differently. The ordinal was added after the before/after counters showed 426 fewer points stored than sent: Antigravity emits a planner step's narrative and each of its tool calls as separate turns under one `step_index`, so keying on the step alone silently overwrote all but the last — one conversation stored 1712 of its 1918 turns while reporting success. The ordinal is omitted at zero, so the identities that were already correct did not change and a forced re-ingest backfilled exactly the missing 426 points.
- `--watch` keeps the process running via fsnotify, coalescing bursts of appends into one pass. `cmd/ai` now cancels the command context on SIGINT/SIGTERM so long-running commands stop cleanly. `TranscriptRooter` is an optional capability interface rather than another method on `Provider`, per the remaining-work item about that interface being oversized.
- `ai history`, `ai search` and `ai log` accept `--remote` to read the collection instead of local transcript files, including short-ID resolution via the facet endpoint. Fields the collection does not carry render as `-`: `sizeCell` now treats a negative size as unknown. `--remote` rejects `--pattern` rather than ignoring it, because matching goes through Qdrant's full-text index.
- Progress reporting: a bar, running point total, elapsed time and an ETA extrapolated from completed conversations, plus a summary ending in the collection's point count either side of the pass. The bar draws only on a terminal, and widths are measured in runes because each bar glyph is three bytes.

The Qdrant REST calls are hand-written against `net/http` rather than using the official client, which is gRPC-first and pulls grpc, protobuf and genproto into a module that otherwise has nine dependencies — a poor trade for five JSON calls. `fsnotify` is a real dependency.

Regression tests use an HTTP test double that evaluates filters, ordering and the paging cursor, so no test touches a real instance. An earlier version of that double returned every stored point regardless of the filter, which made the query tests pass without exercising anything.

## Size limits are now enforced (2026-09-27)

`internal/codecheck` existed and worked but nothing ran it: it was absent from `scripts/build.sh`, `make check` and `.githooks/`, and the tree had drifted to 34 oversized functions. It is now the `size-limits` step of the gate and a `make size-limits` target.

Enforcing it outright would have failed on code nobody is touching, including work in progress, so `.codecheck-baseline` records the functions that were already oversized along with the size each had. The list can only shrink: an unlisted breach fails, a listed function that grew past its recorded size fails, and a listed function that now fits fails as stale so the entry gets deleted. Files past 600 lines are reported as a notice rather than a failure. The checker is now split into `scan.go`, `baseline.go` and `main.go` with tests covering each failure mode, and the gate was verified to reject a deliberately oversized function.

Splitting the 34 baselined functions — mostly cobra constructors whose `RunE` closure holds the whole command body — remains outstanding.

## T3 Code provider (2026-11-30)

- New provider `t3` (`internal/provider/t3`) reads T3 Code's `~/.t3/userdata/statev2.sqlite` through `internal/sqlite`, so the database is only ever opened `-readonly`. One conversation per non-deleted thread: title, model from `modelSelection`, workspace from the thread's worktree or its project root, messages from `orchestration_v2_projection_messages` (`payload_json.text`, ordered by creation). Turn items (tool calls) are not read yet.
- Change detection for ingestion: `UpdatedAt` is the later of the thread row and its newest message, `TotalSizeBytes` the summed UTF-8 byte length of message text, so a streamed reply that edits a message in place is still re-ingested.
- T3 has no memories, skills, plugins, limits, models or accounts of its own: listings return empty, every mutation returns an explicit "not supported" error, and recovery is unsupported rather than reporting a database it never checked as healthy.
- Overlap: threads run with the Claude agent are also written to `~/.claude/projects`, so their text exists under both providers. (Deduplicated later the same day; see the ingest audit below.)
- `ingest --watch` debounce was trailing-only, so a file written more often than the debounce (the T3 database while any reply streams) postponed every pass indefinitely. A burst may now postpone a pass by at most 12 debounces; `TestWatchPassesDuringContinuousWrites` fails without this.
- `scripts/systemd/ai-ingest.service` runs `ai ingest --watch` as a user service.
- Gate: the vulnerability step began failing on advisories published after the last build (Go stdlib html/template, net/http, crypto/x509; `golang.org/x/text` v0.39.0). The toolchain pin moved to go1.26.11 and x/text to v0.41.0; the step was not relaxed.
- Qdrant consolidated to one collection, `ai_history` (the default): the former alias was dropped, the versioned collection it pointed at was restored from a snapshot under the real name (498,490 points and all nine payload indexes verified), then deleted. Its name was removed from the redaction allowlist.
- Live check: the first ingest published 127 threads / 5,618 points (collection 490,956 → 496,574, `provider=t3` count 5,618) and an immediate rerun skipped all 127.

## Ingest audit: duplicates, tool calls, memory (2026-11-30)

Audit of the T3 Code provider, the `--watch` max-wait change and the service unit, plus three requested changes. Figures are from this machine; the Qdrant numbers are in the last bullet.

Defects found:

- `--watch` ran a pass about once a minute forever, with nothing changing. T3's `TranscriptRoots` was its whole data directory, watched recursively, and T3 Code appends to `logs/*.ndjson` continuously; with the new max-wait that became a pass every 12 debounces. `TranscriptWatcher` (optional capability) lets a provider name the files that matter: T3 watches only `statev2.sqlite*` in the data directory itself. `TestWatchIgnoresWritesBesideTheDatabase`.
- Ingesting a conversation re-listed every conversation. `ingestOne` called `GetConversation`, which resolves the id through `ListConversations` and then runs five `git` commands in the workspace; ingestion uses neither result. One pass with four changed conversations read 1.2 GB. `TurnReader` (optional capability, implemented by all four providers) reads the turns from the summary the listing already produced.
- Codex could not be ingested or shown at all on this machine: `GetConversation` failed every conversation with `no such table: thread_artifacts`, a table the installed Codex release does not create. A missing table now means no artifacts. `TestConversationReadableWithoutArtifactsTable`. Not introduced by the audited commits, but it was failing 50 of 50 conversations under `--force`.
- T3 `ListConversations` ignored `HistoryOptions.Last` and returned threads in thread-row order although `UpdatedAt` can come from a later streamed message, so `ai log --last -p t3` could pick the wrong thread. It now sorts by the merged time. `TestNewestActivityListsFirst`.
- T3 `GetConversation` checked for a nil summary that `provider.Find` never returns; removed.
- `ai log --remote` sorted turns by step with an unstable sort, so turns sharing a step came back in point-id (hash) order. It now orders by step, then time, message first.
- `scripts/systemd/ai-ingest.service` orders itself `After=network-online.target`, which does not exist in a user manager and is silently ignored. Left as is: a first pass that cannot reach Qdrant reports the error and the next transcript change retries.
- The max-wait logic itself (`watch.go`) was reviewed and found correct: a burst arms the timer once, later events inside the cap re-arm it, events past the cap leave it armed, and the fired timer clears the burst.

One copy per conversation:

- T3's `orchestration_v2_projection_provider_threads` rows carry `nativeThreadRef.nativeId`, the agent's own session id; for the Claude agent that is the `~/.claude/projects/**/<id>.jsonl` file name. Subagent threads name their task in `forkedFrom.nodeId` (`…native-item:task%3A<id>`), which is the SDK's `agent-<id>.jsonl`. Checked against the files: all 9 sessions of the `claudeAgent` instance and 5 subagents were present under both providers. Sessions of the second Claude instance live in a config directory the Claude provider does not read, so they only ever existed as `t3`.
- The T3 thread is canonical. Compared on four sessions, it covers the same time span and the same tool calls as the transcript (568 `tool_use` blocks against 576 tool items in the largest), and it additionally has the user-visible title, one id across the several agent sessions a thread accumulates when its model changes, and the sessions the Claude provider cannot see. Deleted threads and threads with no items own nothing, so their transcripts are ingested as before.
- `SessionOwner` (optional capability) reports owned sessions; `gatherWork` asks every registered provider, not just the selected ones, so `--provider claude` leaves out the same sessions. Points already published for an owned session are deleted by `provider`+`session_id` filter, only after the owning conversation has a stored offset record, and the session's own offset record goes with them, so the steady state makes no extra requests. A dry run lists each as `would remove` with its point count and owner. If ownership cannot be read the pass reports it and continues; anything published meanwhile is retired by the next pass that can read it.
- Antigravity and Codex use the same mapping. No overlap exists today: T3's Antigravity and Codex sessions are not in the directories those providers read.
- `ai ingest --cleanup` treats an owned session as having no local conversation.

Tool calls for T3:

- Turn items (`orchestration_v2_projection_turn_items`) are read in ordinal order through `sqlite.Each`, which decodes sqlite3's output row by row instead of holding it three times over. `command_execution`, `dynamic_tool`, `file_change`, `file_search`, `web_search` and `subagent` become turns with role `tool`, the tool name in `ToolCall`, the input as `ToolArguments` and the output as content, so `ai log` hides them unless `--tools` is given, as for the other providers. `reasoning` items become thinking-only assistant turns (`--thinking`). Checkpoints, notifications, approvals, handoffs and error items are not conversation and are not read.
- Point identity: a message keeps the step index it had (its position among the thread's messages); items take the step of the message they follow and are told apart by the existing per-step ordinal, as Antigravity's tool calls are. No stored message point changed id and nothing needed deleting. `TestMessagesKeepTheirStepWhenToolsAreAdded`, `TestToolExecutionIsStoredWithItsArguments`.
- The payload has no arguments field, so a `tool` turn that carries its arguments is stored as arguments followed by output. Assistant-role call turns (Antigravity) are unchanged, and still not stored when they have no text — see remaining work.
- Base64 image bodies in tool output (79 items, 19 MB here) are replaced with `[base64 omitted]`.
- Change detection adds the thread's item count to the size marker. The count comes from an index; any aggregate over item payloads reads most of a 945 MB database (measured: 149 MB for `MAX(updated_at)`, 3.7 MB for the count).

Memory:

- The 755 MB systemd reported for the service was page cache, not heap: the process's own RSS stayed near 30 MB. Listing parsed the head of every Claude transcript through a 1 MB read buffer (1,075 files), and the per-conversation re-listing above repeated that for each changed conversation. Everything read is charged to the unit's cgroup.
- Fixes: `TurnReader` (above); Claude summaries remembered in `~/.cache/agent-cli/claude-summaries.json` against each file's size and mtime, so an unchanged transcript is not opened (`TestUnchangedTranscriptIsNotReadAgain`); the head-scan buffer starts at 64 KB instead of 1 MB.
- Measured with the page cache for the transcript directories evicted first, one dry-run pass in a transient unit: 582 MB peak (559 MB file cache, 1.2 GB read) before; 12 MB peak and 4 MB read after for `--provider claude`. A full pass that had to read all 128 T3 threads with their tool calls peaked at 101 MB, almost all of it the largest thread (7,727 items, 26 MB).
- Live result: `ai ingest --dry-run` listed 14 Claude conversations (9 sessions, 5 subagents; 5,484 points) as `would remove`, each naming its T3 thread; the real pass removed exactly those and published 128 T3 threads. Collection 498,808 → 522,569. Per provider before → after: claude 312,430 → 306,946 (−5,484), t3 5,657 → 34,902, antigravity 179,610 and codex 1,111 unchanged. The `t3` count equals the points sent, so every earlier message point was updated in place; 22,750 of them are `role: tool` (16,490 commands, 2,226 `Read`, 1,942 file changes, 201 web searches, 58 subagents). The removed session ids count zero under any provider. An immediate second pass skipped all 953 conversations and removed nothing.
- A watch now sends only what changed. With tool calls the live thread here is 7,763 points, and every pass re-sent all of them (7 s and about 15 MB a minute while it was in use). The watcher keeps one hash per point it has stored, in turn order, and a pass upserts only points that are new or differ; `--force` and one-shot runs send everything as before. The memory is the process's own knowledge of its writes and is not persisted. `TestWatchSendsOnlyNewAndChangedPoints`.
- Not done: a changed conversation is still re-read whole from its source. Reading only new turns would need a per-conversation resume position in the offset store.

## Agent transcripts canonical; Claude tool calls (2026-11-30, later)

The dedupe direction above was inverted at the owner's request: the agent's own transcript is the canonical copy and T3 fills in only what no transcript covers. The earlier section describes what was built first; this one describes what is in the tree.

Claude reader:

- `readClaudeTurns` (baselined at 156 lines) is replaced by `turns.go`; the baseline entry is gone. A `tool_use` block becomes a turn with role `tool`, the tool's name and its input as `ToolArguments`; the `tool_result` that answers it, found by `tool_use_id` in a later record, becomes that turn's content. A result whose call is not in the file (resumed or compacted session) is kept as a `tool_result` turn. Thinking stays on the turn it belongs to, and is a turn of its own when the record holds nothing else. Image blocks, in user messages and in tool results, become `[image omitted]`. The inline `[Tool Call: name]` marker is no longer written.
- Point identity did not need renumbering. The old reader produced at most one turn per record, at (record number, 0): its text and thinking, or just the marker. The new reader still opens every such record's step with a turn — the text/thinking turn, or the first tool call when there is no text — so each stored point is overwritten in place, and results add nothing at their own step. `TestEveryStepTheOldReaderFilledStillOpensWithATurn`; checked on the live collection with `ai ingest verify` (below).
- Existing collections pick this up without `--force`: the offset record now carries a reader version per provider, and a record written by an older reader is not up to date. `TestOlderReaderVersionIsRepublished`.

Linking instead of skipping:

- `SessionOwner`/`OwnedSession` are replaced by `SessionHost`/`LinkedSession`. T3 reports each agent session with its thread id and title. Ingestion tags the agent's points with `t3_thread_id` and `t3_title` (keyword index on `t3_thread_id`, added to the one collection by the existing index step), and tags T3's own points the same way.
- T3 publishes a thread without the parts already published from an agent transcript. Coverage is per provider thread (`turn_items.provider_thread_id` → `nativeThreadRef.nativeId`), or the whole thread for a subagent thread. A session counts as covered only once this machine has stored points for it, so a turn is never stored zero times; hosts are processed after agents so that holds within one pass, and a dry run plans the same way. A thread all of whose agent sessions are covered publishes nothing, notifications included; a thread with an agent whose session id T3 never recorded is never treated as wholly covered.
- Uncovered messages keep the step they have in the whole thread. When a thread's coverage changes, its stored T3 points are deleted and what remains is published again: ids within a step depend on what precedes them, so replacing is the only way to leave nothing stale. The dry run reports each such thread with the points that go and the points it keeps.
- A session continued outside T3 needs no special case now: its transcript is what is published, later turns included. `TestSessionContinuedOutsideItsThreadIsPublishedWhole`.
- A thread rename retags the agent's points although their transcript did not change (the link is part of the offset record).
- `ai log <thread id> --remote` returns every turn of a thread across providers, ordered by time. `--t3-thread` on `ai history`/`ai search` was not added: both command functions are on the size baseline and may not grow, and splitting them is a separate change.

Live result (this machine's points; no other host had published yet):

- The dry run listed 15 T3 threads, 15,961 points, as `would remove`, three of them keeping points of their own (6,012, 4,585 and 206: parts run by agents whose transcripts are not here). The real pass removed exactly those and republished 377 Claude conversations and 114 T3 threads.
- claude 306,946 → 313,787, of which 160,508 are `role: tool` (117,428 `Bash`, 27,355 `Edit`, 12,397 `Read`, 6,433 `Write`); before, none were. t3 35,081 → 29,923 (−15,961 removed, +10,803 kept parts republished). antigravity 179,610 and codex 1,111 unchanged. Collection 522,748 → 524,431.
- `ai ingest verify`: claude 370 ok, 6 empty, 0 stale, 0 missing (one conversation incomplete by two points — the session doing this work, still growing); t3 117 ok, 12 empty (wholly covered), 0 stale, stored 29,923 = expected.
- `t3_thread_id` is indexed (keyword) on `ai_history`, still the only collection, no aliases. Filtering on it returns both providers where a thread is split (the main thread: 6,012 `t3` + 2,205 `claude`), only `claude` for a wholly covered thread, only `t3` for an Antigravity-driven one. 6,313 Claude points are tagged; no `t3` point lacks the tag. A phrase from a covered thread matches under `claude` and not under `t3`.
- About 50,000 older `claude` points belong to sessions with no transcript on this machine any more. They were not touched; `ai ingest --cleanup --dry-run` lists them.

Shared collection (a second machine now publishes into `ai_history`):

- `ai ingest --cleanup` and `ai ingest verify` enumerated every session in the collection and called those with no local conversation orphans — which is every session another machine published. Orphan search, cleanup deletes and the thread replacement above are now restricted to points carrying this machine's hostname. `TestCleanupLeavesAnotherMachinesSessionsAlone`.
- Still shared: point ids do not include the hostname, so two machines holding the same session file would overwrite each other's points for it. (Fixed 2026-12-30, see below.)

## Several Claude config dirs on one machine (2026-11-30, NAS)

The NAS's T3 container runs agents under several Claude config dirs (`~/.claude_cpa`, `~/.claude_alt`, `~/.t3/agents/.claude`). One `ai ingest` per dir meant T3's coverage check only saw its own process's Claude transcripts: 109 of 111 linked T3 threads had their transcript in `.claude_cpa`, so the `main` watcher published them under `t3` in full as well.

- `AI_CLAUDE_EXTRA_PROJECTS` (PATH-style list) adds projects directories read alongside `~/.claude/projects` by the listing, `TranscriptRoots` (so `--watch` watches them) and `findTranscript` (so `purge` also finds transcripts there). The summary cache spans all of them in one begin/finish, so one directory's entries are not pruned by another. `TestExtraProjectsDirsAreListedAndRooted`, `TestExtraProjectsUnsetIsHomeOnly`.
- A session id that exists in two directories is listed once (the later directory wins); point ids are per session, so publishing it from one process is what keeps the points single.
- Memories and the busy check still read only `~/.claude/projects`.
- Live result on the NAS (`hostname=nas`, one watcher reading all three Claude dirs, the others `--provider codex`): the dry run listed 109 T3 threads, 25,295 points, as superseded (927 of their own points kept), which was exactly the set from a separate count by `session_id`. The real pass removed them. t3 25,591 → 1,223, claude 28,319 unchanged, total 53,910 → 29,542. The remaining `t3` hits of a phrase from a covered thread are T3's own items (background-command notices, messages typed into the thread), which no transcript holds.

## Every login of an agent, and Windows (2026-12-30, Pi and Windows PC)

The Pi and the Windows PC keep their T3 agents' transcripts in `~/.claude_cpa` and `~/.codex_cpa`, which `ai` did not read.

- `provider.AgentHomes` finds `~/.claude_<profile>` and `~/.codex_<profile>` beside the default homes. Claude and Codex listing, watch roots and Codex artifacts use all of them; a directory reached under two names is read once. A conversation held by two homes is listed once, from the copy updated last (before, the later directory won). `TestAgentHomesFindsEveryProfileOnce`, `TestEveryCodexHomeIsRead`, `TestSiblingHomesAreReadAndTheNewestCopyWins`.
- Purging is unchanged and stays confined to `~/.claude/projects` and `~/.codex`: for a conversation of another home it removes nothing and warns.
- Windows: Claude Desktop's and Antigravity's data are read from `%APPDATA%`; the redactor drops the computer name from the account name, which otherwise never matched; `sqlite3.exe`'s line endings are normalised; a drive in a `file://` workspace is stored as a path.
- Transcripts copied between machines: the PC's Windows T3 database was merged with Bazzite's, so 120 of its 523 threads and 35 Claude sessions were already stored under the other hostname and would have been taken over. `newestElsewhere` and `after` (`internal/ingest/shared.go`) leave them alone and add only later turns, with the hostname in their point ids; `verify` counts this machine's points and expects the same. `TestCopiedTranscriptStaysWithTheMachineThatPublishedIt`, `TestContinuedCopyAddsOnlyItsLaterTurns`. Not handled: a copy going back and forth between two machines that both continue it.
- A Codex home whose state database has no `threads` table lists nothing instead of failing the provider. `sqlite3` is also looked for beside the executable.
- Codex sessions no longer replace T3's copy of a thread (`partialReaders`): the Codex reader skips tool calls, and on the NAS the replacement would have dropped 30 stored commands and 53 messages found nowhere else. Reading Codex tool calls is the remaining work; then the entry goes. `TestCodexSessionDoesNotReplaceTheThread`.
- `scripts/build.sh` also builds `bin/ai-arm64`.

## Independent audit of the shared-collection work (2026-12-31)

Audited range `b3d44b9..81d5805`. `newestElsewhere` and `after`, described above, are gone. Tests are in `internal/ingest/loss_test.go` and `redact_test.go` unless named.

- Copies are compared turn by turn (`foreignTurns`, `onlyHere`), not cut at the other machine's last turn, which dropped turns that existed only here and, after a coverage change, deleted points without putting them back. The same session matches by time, role and tool, or by step and text. T3's record and an agent's transcript of one thread match by text for messages and within seconds for tools; an unmatched reply within a minute of the other recording counts as a T3 progress note. `TestDivergentContinuationsAreBothPublished`, `TestCoverageChangeKeepsTurnsOnlyThisMachineHas`, `TestAgentTranscriptOfAThreadStoredElsewhereAddsNothing`, `TestFailedCopyLookupPublishesNothing`.
- Only an id another machine already uses is replaced by one with the hostname; own points keep theirs when a copy appears elsewhere.
- Dry runs as a pretended second machine with a copy of all NAS chats: 536 of 536 Claude sessions add nothing. Of T3 threads that are stored as transcripts, a tenth of the turns is added, mostly messages of the user that only T3 has.
- A transcript that cannot be read fails the conversation instead of being recorded as empty, and lines have no length limit. `TestUnreadableTranscriptIsTriedAgain`, `TestRolloutWithAHugeLineIsReadToTheEnd`.
- Redaction: tool arguments are redacted as decoded strings, secrets also match in their JSON-escaped forms, values of secret variables that look like a path or address are judged by what they are, and titles in the log are redacted. No words means no publishing. `verify --deep` compares with redacted text.
- Offsets are saved every 25 conversations and when a pass is stopped. Existing payload indexes are not created again by every pass.
- `sqlite3` opens no console window on Windows; linked `projects` directories are read and watched. Both are untested on Windows itself.
- The description of the root account is no longer taken for a person's name: on the NAS it had removed "and", "login" and "account" from every chat published since November. `TestRootAccountDescriptionIsNotAName`. Stored points keep the gaps until they are published again.
- Not covered: a token pattern directly after an escaped line break in a tool's output (not in its arguments).

## Remaining work, in order

### Data mutations and recovery

- Make account save/switch/fresh transactional, validate allowed DB keys, propagate every DB failure, avoid stale token merges, quote desktop entries, and replace broad `pkill -f` with ownership-aware process control.
- Reject all malformed protobuf encodings, including partial parses/varint overflow; preserve unknown outer fields. Recovery must compare the index before committing and avoid classifying unreadable data as a ghost. Remove fabricated workspace/timestamp defaults. Handle a missing index row explicitly.
- Replace Codex/Claude recovery stubs with honest unsupported/diagnostic results. Never report a healthy database without checking it.
- MCP still needs concurrency conflict detection, provider-specific schemas and scope, conflict reporting, explicit target configuration, secret redaction, and coherent partial-success output. Atomic replacement of one file is not a transaction across all targets. JSONC input is safely rejected, not supported.
- Complete single-file plugin-copy safety, transactional installation, manifest/registration handling, and accurate installed/enabled state. Codex currently installs into a location its own listing ignores.
- Redesign memory sync around provenance, full IDs, deduplication, conflict policies, and provider-compatible storage. Repeated sync must be idempotent. Antigravity backup currently captures summaries rather than all knowledge artifacts. Claude purge includes global instructions. Add restore and scoped preview operations.
- Skill sync must distinguish builtin/custom skills, prevent name collisions, validate compatibility, and surface failed imports. `skill <name>` currently ignores the name. Discovery misses plugin-provided and symlinked skills.

### CLI and data model

- Centralize provider selection and argument validation; remove shadowed global/local flags. Resolve ambiguous prefixes instead of selecting the first match. Define `--last`, zero/negative limits, and mutually exclusive mutations consistently.
- Make JSON/compact output consistent for mutations, errors, empty arrays, and debug data. CSV currently mixes data with footnotes/headings in several commands. Apply color options before constructing styled values; keep ANSI sequences out of machine output.
- Return partial errors explicitly instead of silently skipping provider failures. Stop representing unavailable counts/timestamps/quotas as real zeros/current times. Conversation message counts now use the `CountUnknown` sentinel; timestamps and quotas still fabricate values.
- Tool-call turns that are recorded apart from their result (Antigravity's planner calls) have arguments but no text, and `turnsToPoints` drops them, so those arguments are not searchable remotely. (Claude tool calls and results are read since the later 2026-11-30 change.)
- Separate full transcripts from previews and summaries. Preserve tool calls/results, roles, channels, call IDs, and timestamps. Add scanner-error handling and bounded/streaming reads without silently losing long records.
- Handoffs need the actual initial goal, latest user instruction, complete final response, source provenance, open tasks, and accurate touched artifacts. Current heuristics do not establish task completion.
- Remove guessed model context windows/tiers and guessed quota resets; expose source, age, and uncertainty. Properly parse TOML rather than scanning `model =` lines.
- Correct process CPU units and aggregation, `/proc/stat` parsing with spaces in process names, substring false positives, busy heuristics, and installation discovery.
- Git: include staged diff, handle URI escaping and root paths, report command failures, add timeout/cancellation, and distinguish conflicts and unknown state.

### Architecture, performance, and maintenance

- Split the oversized provider interface into optional capabilities. `TranscriptRooter` is the first of these, added for ingestion's watch mode; the rest of `Provider` is unchanged. Inject paths, clocks, process runners, and provider collections rather than depending on HOME/global registration throughout.
- Avoid rescanning all histories for every detail lookup; cache within one command, push filters into queries, and avoid repeated subprocess/database reads. `plugins list/status` spends roughly 2.3 seconds scanning an AppImage with `strings`.
- Replace hardcoded personal paths and external script assumptions with discovery/configuration and actionable diagnostics. Respect applicable environment/XDG locations.
- Expand contract tests across commands/formats and providers; include malformed/oversized records, missing dependencies, permissions, cancellation, absent providers, ambiguous IDs, and failed writes. Add actual sync tests: the original test named AddRemoveSync did not exercise sync.
- Add CI, toolchain/version provenance, and release documentation. Format validation, static analysis, vulnerability and secret scanning, and size limits are all gate steps now; README command coverage is current as of 2026-09-27. Unsupported features, prerequisites, schema assumptions, and recovery limits still need documenting.

## Read inventory

The baseline Go files, tests, Makefile, module metadata, README, gitignore, and `.references/prompt.md` were inspected. Generated binaries were exercised and their build metadata inspected rather than treated as source. External scripts referenced by the project have not received a full audit; their behavior remains part of the unfinished integration review.
