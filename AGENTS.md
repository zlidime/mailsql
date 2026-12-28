# mailsql: guide for coding agents

More than one AI model works on this project. This file is the shared handover.

**Read [CLAUDE.md](CLAUDE.md) first, whatever model you are.** It holds the design, the
decisions and the safety rules, and it applies to every agent. It is not repeated here, so
that there is only one version. [README.md](README.md) is for users.

## Rules that must not be broken

- Never add code that sends mail: no send, reply, forward or draft. The access mailsql has
  would allow it, so never loosen `guard` in `client.go`. `TestGuard` checks it.
- `DELETE` only moves mail to Trash, after a preview and a "yes" from the user. Trash exactly
  the previewed IDs.
- A Gmail search may return too much, never too little.
- Never write mail bodies to disk.
- Never put credentials, tokens or real mail (senders, subjects, addresses) in the repo,
  tests, logs or this file. Use `example` domains in tests.
- Do not run commands against the user's real Gmail unless they ask. Use `--demo`. Reading
  `~/.config/mailsql/` is never needed.
- Do not commit or push unless the user asks.

## Commands

```sh
go build ./cmd/mailsql
go vet ./...
gofmt -l .                                    # must print nothing
go test ./...
go test -race ./internal/gmail ./internal/tui ./cmd/mailsql # these use goroutines
go test -race -run 'Quick|Check' ./internal/engine
go run ./cmd/mailsql --demo                   # TUI on a made-up mailbox
go run ./cmd/mailsql --demo "EXPLAIN SELECT * FROM mail WHERE unread"
```

The first build compiles Google's libraries and can take minutes. The tests need neither
network nor credentials.

## Where things are

| File | What it does |
|---|---|
| `internal/engine/mailbox.go` | the `Mailbox` interface, `Message`, Gmail quota costs |
| `internal/engine/plan.go` | parses and checks SQL, finds the scans, picks subqueries to run first |
| `internal/engine/translate.go` | `WHERE` to Gmail search: the translation rules |
| `internal/engine/search.go` | builds and quotes the Gmail search text |
| `internal/engine/like.go` | `LIKE` that ignores case for all letters |
| `internal/engine/engine.go` | runs a plan: list, fetch, load into SQLite, query; delete preview |
| `internal/engine/quick.go` | approximate counts by sender without reading every mail |
| `internal/gmail/auth.go` | sign-in and token file |
| `internal/gmail/client.go` | API calls, quota limiter, retries, and the guard against sending |
| `internal/gmail/message.go` | headers, addresses, body text |
| `internal/gmail/cache.go` | SQLite cache and label sync |
| `internal/fake/` | fake mailbox that searches by whole words, and the demo data |
| `internal/text/` | output shared by the CLI and the TUI |
| `internal/tui/` | `tui.go` handles keys and tasks, `view.go` draws, `complete.go` offers column names |
| `docs/demo.gif` | recording of `--demo` for the README; never record real mail |
| `docs/setup/` | the longer setup guide, and screenshots; no addresses, browser tabs or client IDs in them |

## Things that are easy to get wrong

- `modernc.org/sqlite` can register a function name only once. `like` is therefore
  registered with -1 (any number of) arguments.
- The mail table's columns are listed in both `columns` and `createTable` in `engine.go`,
  and the rows are built in `session.run`. Change all three together.
- `date` is text in local time. SQLite's `date('now')` is UTC.
- `sender` is `Name <address>`, so one address can appear under several names. `address` and
  `domain` are worked out from it by `addressOf` when rows are loaded, not stored; a local
  part before `@` is required (`@example` is ignored).
- `recipient` holds To, Cc and Bcc, searched as `{to:x cc:x bcc:x}`.
- Labels are IDs in the cache and names in results. They are sorted, so that
  `GROUP BY labels` works.
- Never delete or replace a cache file that may be in use: SQLite then refuses all writes with
  "readonly database". Empty it instead, as `ClearCache` does.
- `application_id` in the cache file only says that `cache.wipe` has run. It is not `cacheVersion`.
- If you change the cache table, raise `cacheVersion`. The old file is then rebuilt, and the
  user has to wait for all their mail to be read again, so avoid it.
- The fake mailbox returns an error for any search syntax it does not know. Teach it new
  syntax only if real Gmail has it.
- `TestNothingMissed` and `TestInnerFirst` guard the main rule. Add cases there when you
  change the translation.
- TUI tests check that every screen fits the window exactly.
- `TestCacheAfterStop` fails now and then with "read 61 mails, want 60": a request of the stopped
  query reaches the stand-in server late and is counted in the next one. Only the count is wrong.
- `session.fetch` takes `body` per plan and tracks `hasBody` per message ID so metadata-only
  inner subqueries do not fetch bodies or overwrite already-fetched bodies. A mail can
  therefore be read twice. `Cost` counts both reads, and `Result.Cached` counts only mails
  that needed no call at all. `TestCostIsUpperBound` guards this.
- In `sqlc-dev/meyer`, `ast.Star` covers both `*` and `tbl.*`, and `parser.ParseString`
  rejects `DELETE ... ORDER BY ... LIMIT ...` by default (`UpdateDeleteLimit` is false).
- A `DELETE` can go wrong by missing mails too: if a subquery misses some, `NOT IN` or
  `HAVING` can pick mails it should not. `NewPlan` therefore refuses text conditions
  (`LIKE`, `=`, `IN (...)`, `IN (SELECT ...)`) actually sent to Gmail from the subqueries of a
  `DELETE` without `--strict`. `Plan.sentText` looks for them, also in the plans of subqueries
  that run first: those nested in them do not show up in the outer plan's `Later`.
  `TestDeleteWithTextInSubquery` checks it.
- `guard` compares the whole request path and body. A new kind of write, such as undoing a
  delete, is refused until `trashRequest` allows it. Ask the user before you do that.
- `Mailbox.List` is called from several goroutines at once (`listSenders`), and `Mailbox.Inbox`
  while another method runs. `Inbox` must not touch `labels`, `history` or `stale` of `Client`.
- In an approximate result most of `Result.Mails` is missing. Call `Engine.Check` before you
  show or trash mails behind a row. `simple()` rejects `WITH` CTEs because `Check` runs only
  `SELECT id, address FROM ...`, and `sortBySender` skips addresses where
  `contains("address", a) == nil` (no word runes) so it cannot list the whole mailbox.
- `check` in `plan.go` walks the whole statement, and `ast.Walk` goes on to the next node after
  a problem. Keep the first error, or a later check overwrites it.
- `ast.Walk` also visits the name of a function and an alias as an `*ast.Ident`. `date('now')`
  looks like the column `date` if you do not skip the name. `checkGroups` skips the name and
  walks `Args`, `OrderBy`, `Filter` and `Over` on non-aggregate calls.
- A name in double quotes is a column, an alias or text. Only `quotedText` decides that.
- In the TUI, marks stay when the user goes back, so D can cover mails of several lists.
- Set `Exact` in tests that compare a search with reading everything.
- Changing `scope` in `auth.go` makes the user sign in again.
- `Client.Trash` sets `stale`, so that the next query brings the cached labels up to date.
- The demo mails are from 2022 to 2025. A query for recent mail finds nothing there, so the
  TUI starts with `DemoSQL` for `--demo` and `StartSQL` for Gmail.
- Without an answer on standard input, the CLI takes the question before a `DELETE` as No.

## State on 2026-12-28

All build steps of CLAUDE.md are done. `gofmt`, `go vet`, `go test ./...` and
`go test -race` pass. The remote `origin` is on GitHub. Treat everything
in it as public: no real mail, addresses or credentials, also not in commit messages.

Checked on a real Gmail account:
- Sign-in with an app in "Testing" status, also the new one for `gmail.modify`.
- Sign-in and a query with an app of the type "Personal".
- `EXPLAIN`, `unread`, `date >=`, grouping.
- `sender LIKE` for a whole word: same count with and without `--strict`.
- `subject LIKE` for a phrase of two words: 12 mails with and without `--strict`.
- `NOT unread OR subject LIKE`, with a date: 18 mails with and without `--strict`.
- `recipient LIKE`: 208 mails with and without `--strict`. Every mail in that period matched.
- `body LIKE` for a whole word: 36 mails with and without `--strict`. Gmail returned one more,
  which SQLite dropped.
- `size > 1000000` over the whole mailbox: the user reports the same numbers with and without
  `--strict`. `size <` has not been compared.
- `has_attachment`: 6 mails. The user looked in Gmail and says they have attachments.
- `sender IN (SELECT ...)` with 10 senders.
- `domain =`: same count as grouping by `domain`.
- Queries in the TUI, and opening a sender to list its mails.
- A count by `address` of over 7,000 mails, all from the cache.
- Moving mail to Trash with D in the TUI. The user reports that it worked, twice; the number of
  mails is not known.
- The inbox count and size in the corner of the TUI. The user reports that it works; the numbers
  are not known.
- The cache: a repeated query took every mail from it.

Not checked on a real account yet:
- That a "Personal" app stays signed in for more than 7 days (created on 2026-12-26), and moving
  mail to Trash with it.
- A `DELETE` statement that matches something. It uses the same call as the TUI. So far two
  ran, and matched nothing.
- More than 500 mails in one go (`--max-delete`).
- Approximate counts: how long they take, and how far they are off compared with `--exact`.
- Label changes and an expired change log. Only tested against a stand-in server.
- `--clear-cache`, and the one-time cleaning of a cache made before 2026-12-28.

## Next

Ask the user before starting.

1. The user tries a `DELETE` statement on a few real mails. Ask how it went.
2. Compare a count by `address` with and without `--exact`.
3. Try the rest of what is listed above as not checked.

## Handing over

Before you stop:
1. Run `gofmt`, `go vet` and all tests. If something fails, write it here.
2. Update "State" and "Next" above, and add to "easy to get wrong" what cost you time.
3. Put design decisions in CLAUDE.md, not here. Do not list changes here: git history has them.
4. Suggest a commit to the user, so that each agent's work can be seen and undone.

Only one agent should edit the working tree at a time. Run `git status` and `git diff` when
you start, and leave changes you did not make alone.
