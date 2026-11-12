# Duplication audit — 2026-09-28

Scope: the whole tree at `6ef5af2`, read against `skills-public/coding-dev.md` and
`code-languages/go.md`, with the emphasis the request named — code that already
exists somewhere in the project but is not used everywhere it applies, especially
in account read/backup/restore/switch and conversation scrape/store/ingest.

Nothing here was changed. The build gate (`scripts/build.sh`) passes all 15 steps
on this commit: toolchain, formatting, whitespace, modules, vet, Staticcheck,
size-limits, race tests, debug tests, release build, debug build, binary
vulnerabilities, secrets, smoke, shell syntax. So every finding below is latent
design debt, not a failing check.

Findings are ordered by what they cost: first the ones where using the existing
helper also fixes a correctness or safety gap, then the ones that are only
repetition.

---

## A. An existing helper is bypassed, and the bypass is also a bug

### A1. Four different ways to talk to `sqlite3`; the safe one is used twice

`internal/sqlite/query.go` is the project's SQLite reader: `-readonly`, `-json`,
a 10-second `CommandContext` timeout, stderr captured into a wrapped error, rows
decoded into a typed struct. Its doc comment says it exists to avoid
delimiter-based text parsing.

It is used in exactly two places — `codex/conversations.go:39` and
`codex/memories.go:31`. Everywhere else builds its own:

| Site | How | What is lost |
| :--- | :--- | :--- |
| `antigravity/state.go:15` `readVscdbB64Proto` | `exec.Command` + `bytes.Buffer` | no timeout, no readonly, key interpolated into SQL |
| `antigravity/conversations.go:28` | `exec.Command`, same query shape | as above — **and it duplicates `readVscdbB64Proto` in the same package** |
| `antigravity/account.go:107,181,196` | `exec.Command`, `_ = cmd.Run()` | every DB error discarded; write path |
| `codex/conversations.go:112,137` | `exec.Command`, `\x1f` separator, `_ = cmd.Run()` | hand-split text rows, errors discarded |
| `codex/memories.go:87,124` | `exec.Command`, manual `''` escaping | write path, errors partly discarded |
| `claude/account.go:550` `defaultExecSqlite` | own `sqlite3` binary discovery with five fallback paths | a second, unrelated resolution policy |

Three consequences worth separating:

- **`antigravity/conversations.go:28` is a verbatim reimplementation of
  `readVscdbB64Proto`** from the same package — same table, same `key='%s'`
  select, same base64 decode. One of the two should not exist.
- **`sqlite.Query` has no write sibling**, which is why every mutation went
  ad-hoc. `antigravity/account.go:178-182` escapes the *value* (`ReplaceAll(v,
  "'", "''")`) but interpolates the *key* raw; `codex/memories.go:116-122`
  escapes three fields by hand. A single `sqlite.Exec(path, stmts...)` taking
  parameters — or feeding statements on stdin as `claude/account.go` already
  does for cookies — removes six hand-rolled escapes.
- **`_ = exec.Command(...).Run()` in the account write path** means
  `SwitchProfile` reports success after writing nothing at all: if `sqlite3` is
  missing, or the DB is locked by a still-running IDE, `ai account switch`
  prints "Successfully switched" and relaunches the IDE with the old session.
  The existing audit lists "propagate every DB failure" as remaining work; this
  is where it bites, and `sqlite.Query`'s error wrapping is the pattern to copy.

### A2. `fsutil` confinement is used for plugins but not for skills or memories

`internal/fsutil/files.go` exists precisely so provider deletes are confined:
`Remove` validates the name is a single entry and goes through `os.OpenRoot`.
All three plugin uninstallers use it (`claude/plugins.go:105`,
`antigravity/plugins.go:79`, `codex/plugins.go:102`).

`PurgeSkills` does not, in any provider — `claude/skills.go:72`,
`codex/skills.go:75`, `antigravity/skills.go:79` all call `os.RemoveAll` on a
joined path. Neither does `antigravity/memories.go:97`, which calls
`os.RemoveAll(parent)` on a directory derived from scanned data. The names come
from `os.ReadDir` of a directory the tool owns, so this is not exploitable
today; the point is that the three purge loops are the same eight lines three
times, the confinement decision was already made and written down, and these
loops did not get it.

All three purge loops also share the same swallow: `os.ReadDir` failing returns
`0, nil`, so "the skills directory is unreadable" is reported identically to
"there were no skills". §10 of `coding-dev.md` — never swallow an error
silently.

### A3. `idutil.ShortID` competes with two ad-hoc truncations

`internal/idutil/idutil.go` defines the project's short ID: an 8-char SHA-256
prefix, with `Match` accepting either the raw ID, the short ID, or a prefix of
either. `history`, `lasts`, `id`, `conversation` and `search` all render
`idutil.ShortID`.

Two places invent their own instead:

- `codex/accounts_read.go:44-47` takes `accID[:8]` — a *prefix of the raw ID*,
  not the hash. So `ai account list` shows a Codex account under an identifier
  that `idutil.ShortID` would never produce. `idutil.Match` happens to accept
  raw prefixes, so lookup still works; the displayed value is simply from a
  different scheme than every other row in the same table.
- `cli/account.go:223-225` does `if len(idStr) > 12 { idStr = idStr[:8] }`,
  a third scheme, and one where an ID of 9–12 characters is printed in full
  while a 13-character one is cut to 8.

Compare `claude/accounts_read.go:62`, which does use `idutil.ShortID` for the
same purpose. Three schemes for one concept in one table.

### A4. `cleanTitleText` exists twice, with the better copy unused elsewhere

- `antigravity/wire.go:117` — unescapes literal `\n`/`\t`/`\"`, strips leading
  markdown (`stripTitleRegexp`), falls back to the first line, truncates at 80.
- `claude/conversations.go:541` — same name, same package role, but only the
  first-non-empty-line and 80-char truncation. No markdown stripping, no
  unescaping, and no fallback, so it returns `""` for a title that is entirely
  markdown punctuation.
- Codex has neither: `codex/conversations.go:65` takes the DB `title` column
  as-is.

Three behaviours for "turn the opening message into a title". Antigravity's is
the one that handles the real inputs; promoting it to a shared package and
deleting the Claude copy makes Claude titles strictly better and gives Codex
cleaning it currently has none of.

Both truncate with `candidate[:80]` / `t[:80]` on a byte index, which can split
a multi-byte rune and emit `U+FFFD`. `cli/ingest_progress.go` already measures
in runes for exactly this reason; the same care did not reach the title path, or
the two 300-byte previews in `cli/lasts.go:139,148`.

### A5. `HistoryOptions.Workspace` is dead, and its filter is implemented twice

`provider.HistoryOptions.Workspace` is set by `cli/history.go:44` and
`search/search.go:271`, and read by **no provider** — grep for `opts.Workspace`
under `internal/provider` returns nothing. Both callers therefore re-filter
after the fact, with the same predicate written out twice:

- `cli/history.go:94-113`
- `search/search.go:279-298`

Same `TrimPrefix("file://")` → `filepath.Clean` → "equal, or one is a path
prefix of the other" logic, same `ws == "." || ws == ""` skip, duplicated
literally. `cli/history.go:47-50` additionally has to zero `Limit` and `Last`
because the field it passed does nothing, so per-provider limits would truncate
before the real filter ran.

Either providers honour the field (and push the filter into the Codex SQL query,
which is the only one that could), or the field is deleted and the predicate
becomes one function. Today it is the worst of both: a field that looks
honoured, and one predicate maintained in two files.

---

## B. Account read / backup / restore / switch

### B1. Claude and Antigravity have parallel profile stores with no shared contract

Both packages export the same five names with the same meanings — `ProfilesDir`,
`ProfileInfo`, `ListProfiles`, `SaveProfile`, `SwitchProfile`, `FreshSession` —
and nothing in the type system says so. The consequences all land in
`cli/account.go`:

- The provider-resolution block is written three times, once per subcommand
  (`account.go:45-60`, `82-109`, `131-146`), each repeating the hardcoded
  `p.Name() != "antigravity" && p.Name() != "claude"` check and the silent
  default to `"antigravity"`.
- Dispatch is `if selected == "claude" { claude.X() } else { antigravity.X() }`,
  three times.
- `antigravityProfileExists` / `claudeProfileExists` (`account.go:168-178`)
  reconstruct each provider's on-disk layout *in the CLI* — `<dir>/<name>.json`
  for one, `<dir>/<name>/profile.json` for the other. The CLI now knows a
  storage detail that belongs to the provider, and a change to either layout
  breaks `ai account switch` name resolution silently.

A `ProfileManager` optional capability — the same shape as the existing
`TranscriptRooter`, which the audit log already cites as the precedent for
keeping `Provider` from growing — collapses all three blocks to one resolve +
one dispatch, moves `ProfileExists` behind the provider, and turns "Codex has no
profiles" from a hardcoded string comparison into a missing interface (with an
honest "not supported" instead of the current silent fallthrough to
Antigravity when `-p codex` is absent).

### B2. `GetAccounts` profile-merge is the same 45 lines twice

`claude/accounts_read.go:76-131` and `antigravity/accounts_read.go:69-115`:
identical structure — get active, remember its email, list profiles, per profile
compute `isActive`, set `activeIn` to the display name or `"-"`, fall back to
`prof.Name` for the display name, append; then the same "if nothing matched,
prepend the active account" tail, character for character. The only real
difference is which fields establish identity (Claude compares UUID *or* email,
Antigravity email only) and the `ActiveIn` label, which is already
`ProviderInfo.DisplayName`.

Codex (`codex/accounts_read.go:70-76`) returns just the active account, so the
merge has no third copy yet — it will the moment Codex gets profiles.

### B3. Process stop / launch / desktop shortcut, twice, with the fix applied once

`claude/account.go:357-381` `StopClaude` and `antigravity/account.go:202-224`
`StopAntigravity` are the same three-phase escalation: `pkill -INT`, poll
`pgrep` six times at 500 ms, `pkill -TERM`, poll six more, `pkill -9`, sleep.
Identical loop counts, identical sleeps, differing only in the process pattern.

The difference matters: the audit log records replacing broad `pkill -f` with
ownership-aware control, and `StopClaude` does pass `-u <uid>`.
`StopAntigravity` does not — it still signals `antigravity-ide` processes owned
by any user on the machine. The fix was written once and never applied to its
twin, which is exactly what sharing the helper would have prevented.

Same shape for launch (`LaunchClaude:384` / `LaunchAntigravity:226`): both do
candidate-path stat, `LookPath` fallback, `SysProcAttr{Setsid: true}`,
`cmd.Start()`. And for the desktop entry (`createDesktopShortcut:506` vs the
inline block at `antigravity/account.go:131-151`): same `~/Desktop`, same
`[Desktop Entry]` template, same `0755`, same unquoted `Exec=` line — the
remaining-work item "quote desktop entries" has to be fixed in two places
because there are two writers. They have also drifted: Claude's points at
`ai account switch <name> -p claude`, Antigravity's at an external
`~/.local/bin/antigravity-switcher.sh` that this repo does not install.

Also note `claude/account.go:425` `copyFile` — a private copy helper alongside
`fsutil.CopyDir`, which is fine as a distinct operation, but it belongs in
`fsutil` next to its sibling rather than in a provider's account file.

### B4. Auth-key lists are written out three times in one file

`claude/account.go` repeats the set `lastKnownAccountUuid`,
`oauth:tokenCache`, `oauth:tokenCacheV2`, `windowSizeWasSignedIn` +
`dxt:allowlist*` prefix scan in three places: extract (`156-165`), strip for
fresh (`325-333`), strip before restore (`487-495`). Three copies of a security
boundary: a key added to one is silently not cleared by `FreshSession`, leaving
a token behind on a supposedly clean session. `authCookieNames` at `539` shows
the right shape — one package-level list — and the `namesList` join is itself
built three times (`592`, `598`, `618`).

---

## C. Conversation scrape / store / ingest

### C1. `GetConversation` is the same 20-line preamble in all three providers

`claude:140-167`, `codex:92-120`, `antigravity:219-247`: list with
`HistoryOptions{Search: id}`, loop for `idutil.Match`, `nil` → "not found: %s",
then re-derive the transcript path. Then all three run the identical
initial-prompt / last-response fold (`claude:169-180`, `codex:122-133`,
`antigravity:248-259`) — and `ingest/query.go:361-366` is a fourth copy of that
same fold for remote records. `AuditConversation` is then a fifth and sixth
near-verbatim block (`claude:194`, `codex:171`, `antigravity:160`): same
`if id == "" { Last → GetConversation }` prologue, same dossier construction,
same turn loop. Only Claude's adds the `TODO.md`/`AGENTS.md` task scan, and only
Claude's omits `TouchedArtifacts`.

A `provider.DeriveEndpoints(turns)` plus a shared `auditFromDetail(p, detail)`
removes six copies. It would also settle, in one place, whether the dossier
carries artifacts — right now Claude's silently does not.

### C2. Codex re-queries a path it already has, by the unsafe route

`codex/conversations.go:108-116`: `GetConversation` shells out to
`sqlite3` to fetch `rollout_path` for the thread, with the ID interpolated into
the SQL and `_ = cmd.Run()` discarding the error. But `matched.TranscriptPath`
already holds that exact value — `ListConversations:79` set it from the same
column in the same table, three lines earlier in the call chain, via
`sqlite.Query`. The query is redundant, less safe than the one it duplicates,
and silently yields an empty path on failure, which `readRolloutTurns` then
reports as a zero-turn conversation.

`137-155` is the same pattern for artifacts: `-separator "\x1f"` and manual
`strings.Split`, which is the delimiter parsing `internal/sqlite`'s package
comment says it exists to replace.

### C3. Three transcript readers, three answers for the same sub-problems

`readClaudeTurns` (claude:384, 156 lines, baselined),
`readRolloutTurns` (codex:224, 143 lines, baselined) and
`readTurns` (antigravity/transcript.go) legitimately differ — three unrelated
on-disk formats, and `coding-dev.md` §3's "no abstraction for one or two call
sites" argues against a grand unified parser. But four sub-problems inside them
are format-independent and answered differently in each:

| Sub-problem | Claude | Codex | Antigravity |
| :--- | :--- | :--- | :--- |
| missing timestamp | `time.Now()` (`:504`) | `time.Now()` (`:342`) | left unknown (per the 2026-09-16 repair) |
| tail limit | keeps first user turn (`:529-536`) | plain tail (`:359-363`) | own rule |
| oversized record | `Scanner` 5 MB cap, record dropped | `Scanner` 5 MB cap, record dropped | — |
| scanner error | ignored | ignored | ignored |

The timestamp row is a live inconsistency: the audit log records fixing
fabricated timestamps for Antigravity, and the remaining-work list still says
"Stop representing unavailable counts/timestamps/quotas as real zeros/current
times". `provider.CountUnknown` was introduced for exactly this and got the
count right in all three; the timestamp never got its equivalent, so the same
class of defect survives in two of three readers. Extracting
`parseTurnTimestamp` and `tailTurns` would make that a one-line fix instead of
three.

There is also no `SizeUnknown` to match `CountUnknown`: the bare `-1` is written
at `ingest/query.go:214`, `ingest/query.go:339` and read at `cli/ui.go:300`,
with the invariant living only in comments.

### C4. Workspace URI normalisation, ten sites, two behaviours

`TrimPrefix(dir, "file://")` appears at `gitutil/git.go:32`,
`ingest/points.go:94`, `cli/history.go:95,100,167`,
`search/search.go:281,291,309,353,373`. Five of those also `filepath.Clean`;
five do not, so `history --workspace` and the `ProjectPath` written into Qdrant
can disagree about the same directory (a trailing slash or a `..` survives into
the payload and then never matches a filter built from a cleaned path).

This is the case `coding-dev.md` §7 names directly — "model domain values as
types, not primitives". A `provider.Workspace` type that parses once at the
provider boundary and exposes `Path()` / `Display()` removes ten call sites and
the two-behaviour split with them. It is also what makes `ingest`'s
`project_path` filter trustworthy, since Qdrant matches the stored string
exactly.

### C5. Provider selection, twelve copies

```go
if name != "" { p, err := provider.Get(name); ...; list = []Provider{p} } else { list = provider.All() }
```

at `cli/skill.go:28`, `account.go:188`, `status.go:32`, `lasts.go:36`,
`plugins.go:171`, `id.go:35`, `history.go:59`, `log.go:96`, `memory.go:34`,
`limits.go:30`, `models.go:32`, `search/search.go:234`, `ingest/ingest.go:250`.
`id.go:34-48` has the three-branch variant (flag, then global, then all);
`ingest.go:250` adds the "no providers registered" error nobody else gives.
Already on the remaining-work list as "centralize provider selection"; recorded
here with the sites enumerated.

The related "resolve a conversation across providers" has four copies with
**three different semantics**:

- `cli/conversation.go:68-74` — first match wins
- `cli/log.go:143-149` — first match wins
- `cli/id.go:51-90` — first match wins
- `cli/audit.go:45-57` — **detects ambiguity and errors**

The correct behaviour (and the one the remaining-work list asks for: "Resolve
ambiguous prefixes instead of selecting the first match") is already written, in
`audit.go`. It just was not reused, so `ai log <ambiguous-prefix>` silently
picks whichever provider registered first. `ingest/query.go:263`
`resolveSessionID` is a fifth implementation, for the remote path, and it also
reports ambiguity properly.

"Pick the provider with the most recent activity" is duplicated verbatim between
`cli/log.go:93-118` and `cli/audit.go:59-75`.

### C6. `extractPlanTasks` and `existingDirs`

`extractPlanTasks` is byte-identical in `claude/conversations.go:555` and
`antigravity/conversations.go:321`. `extractSkillDescription` is byte-identical
in all three providers (`claude/skills.go:80`, `codex/skills.go:83`,
`antigravity/skills.go:87`). `existingDirs` (`claude/conversations.go:580`) is
open-coded again as the loop bodies of `codex:369-378` and
`antigravity/conversations.go:333-346` — three `TranscriptRoots` doing the same
stat-and-keep.

---

## D. Smaller items found in passing

- **Hardcoded personal paths**, already on the remaining-work list, still
  present: `claude/account.go:401` `/home/blu/AppImages/claude.appimage`;
  `claude/nudge.go:20` and `claude/patcher.go:155` under
  `/run/media/system/Data/Scripts/`; `antigravity/provider.go:33` and
  `antigravity/account.go:227` `/var/home/linuxbrew/...`;
  `antigravity/recovery.go:201` a fabricated default workspace of
  `file:///run/media/system/Data/Projects`. The last is the worst of the set —
  it is not a lookup fallback, it writes one machine's path into recovered data.
- **`cli/id.go` has no `--remote`**, though `history`, `search` and `log` all
  gained it. `ingest.RemoteConversation` already resolves short IDs, so the
  capability exists and one command does not expose it.
- **`ai id` cost**: step 1 calls `GetConversation(query)` on every provider,
  each of which lists everything and parses a transcript, before any cheaper
  lookup (MCP name, skill name) is tried. Reordering cheap-to-expensive costs
  nothing and matches the "avoid rescanning all histories for every detail
  lookup" item.
- **`codex.RecoverConversations`** (`conversations.go:214-222`) returns
  `"status": "healthy"` as a literal without opening the database. The
  remaining-work list already says "Never report a healthy database without
  checking it"; noting that it is a constant, not a stale check.
- **`.codecheck-baseline` still carries 34 entries**, 25 of them cobra
  constructors. Most of the duplication above sits inside those closures, so
  extracting the shared helpers named here is also the cheapest route to
  shrinking that list — several entries would fall below 100 lines as a side
  effect rather than needing a dedicated splitting pass.

## Suggested order

1. **A1 + C2** — one `sqlite` read/write surface, with errors propagated. Fixes
   a silent-success switch, removes six hand-rolled SQL escapes and one
   redundant query. Highest correctness-per-line.
2. **B1** — `ProfileManager` capability. Unblocks B2/B3/B4 by giving them a
   place to live, and deletes the CLI's knowledge of profile layouts.
3. **B3 + B4** — shared stop/launch/shortcut and one auth-key list. Carries the
   `-u <uid>` fix to Antigravity and makes `FreshSession` complete by
   construction.
4. **C1 + C6** — shared dossier/endpoint derivation and the three identical
   helpers. Pure deletion, and it should move several baseline entries.
5. **A5 + C4** — one workspace type, one workspace predicate; delete or honour
   `HistoryOptions.Workspace`.
6. **C5** — centralised provider and conversation resolution, taking `audit.go`'s
   ambiguity handling as the shared version.
7. **A3, A4, C3** — one short-ID scheme, one title cleaner, extracted timestamp
   and tail helpers (plus `SizeUnknown` beside `CountUnknown`).

Each step wants a regression test at the point where the behaviours currently
disagree — ambiguous-prefix resolution, a switch against a locked DB, a fresh
session that must leave no auth key, a title made only of markdown, an uncleaned
workspace path reaching a Qdrant filter.
