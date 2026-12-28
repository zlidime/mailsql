# mailsql

Query and clean up Gmail with SQL. A Go program translates SQL into live Gmail API
calls. It has a TUI and a CLI.

```sql
SELECT * FROM mail WHERE body LIKE '%invoice%' AND sender LIKE '%Vlada%';
-- Gmail search: from:Vlada invoice

SELECT sender, count(*) FROM mail WHERE unread GROUP BY sender ORDER BY 2 DESC;

DELETE FROM mail WHERE sender IN (
  SELECT sender FROM mail WHERE date < '2024-01-01'
  GROUP BY sender HAVING count(*) > 200);
```

## Status

All build steps are done: engine, fake mailbox, CLI, TUI, the live client with a cache, and
`DELETE` on live mail.
AGENTS.md lists what has been checked on a real account and what comes next.
Moving real mail to Trash works from the TUI. Next: the checks still open in AGENTS.md.

## Decided

- Written in Go.
- Search, group and delete only. Never send mail: no send, reply, forward or draft code.
- Runs on live data through the Gmail API. No full mailbox sync.
- No DuckDB.
- Has a TUI.

## Proposed (change if there is a better option)

- `DELETE` moves mail to Trash. No permanent delete.
- SQL parser: `github.com/sqlc-dev/meyer` (SQLite dialect, pure Go). Tested, in use.
- Query execution: `modernc.org/sqlite`, in memory (no CGo).
- TUI: Bubble Tea v2, with Bubbles and Lip Gloss.
- Gmail: `google.golang.org/api/gmail/v1` and `golang.org/x/oauth2`.

Checked in December 2026. All of these are in use.

## How a query runs

1. Parse the SQL.
2. For each reference to `mail`, translate its `WHERE` into a Gmail search.
3. `messages.list` returns IDs. Fetch those messages.
4. Load the rows into an in-memory SQLite table.
5. Run the original SQL in SQLite. It does `GROUP BY`, `HAVING`, sorting, subqueries,
   and reapplies the full `WHERE`.

If a query references `mail` more than once, run one scan per reference and load the
deduplicated union. Step 5 reapplies each `WHERE`, so this stays correct.

Exception: `sender IN (SELECT ...)`, and the same with `address` or `domain`, runs the
subquery first, then searches only for the senders it found (`{from:a from:b}`). Without
this, the outer scan reads the whole mailbox.
- The subquery's result is frozen in a table that replaces it in step 5. Running it again
  on other rows could give other senders (`LIMIT`, for example).
- Only if the subquery can run on its own: no outer columns or outer `WITH` tables.
- If it finds nothing, the outer scan is skipped.
- Not for `NOT IN`, not with `--strict`, and not above 100 senders. Those use the normal scan.
- A statement never lists the same search or fetches the same message twice (except
  that a metadata-only inner subquery fetches bodies later only for outer matches).
- `EXPLAIN` does not run the subquery, so its API call count is an upper bound. It counts
  a mail twice if it may be read without and then with its body.

## Table `mail`

`id, thread_id, sender, address, domain, recipient, subject, date, labels, size, unread,
has_attachment, body`

- `sender` is `Name <address>`. `address` is the bare address and `domain` the part after
  its `@`, both in lower case and compared without regard to case. They are worked out from
  `sender`, so the cache does not hold them. Empty if there is no address.
- Fetch `body` only when the query uses it. `SELECT *` does.
- Otherwise use `format=metadata`. It does not reveal attachments, so get
  `has_attachment` from a second list call with `has:attachment`.
- Prefer the text/plain part for `body`. Fall back to HTML converted to text.

## Translation rules

Main rule: the Gmail search may return too much, never too little. SQLite removes
extras but cannot recover missing rows. If a condition cannot be translated safely,
do not send it to Gmail.

| SQL | Gmail |
|---|---|
| `sender LIKE '%x%'` | `from:x` |
| `address = 'x'`, `domain = 'x'` | `from:x`, also for `LIKE` and `IN` |
| `recipient LIKE '%x%'` | `{to:x cc:x bcc:x}` (split on commas, since the column joins To, Cc and Bcc) |
| `subject LIKE '%x%'` | `subject:x` |
| `body LIKE '%x%'` | `x` (also matches other fields) |
| `date >= / <` | `after:` / `before:` in epoch seconds, widened by 1 second |
| `size >` / `<` | `larger:` / `smaller:` in bytes, with room of 10% and 1,000 bytes |
| `unread` | `is:unread` |
| `has_attachment` | `has:attachment` |
| `a AND b` | send whichever sides translate |
| `a OR b` | `{a b}`, only if both sides translate |
| `NOT` | exact conditions only (unread, attachment), never text |

Known exception: Gmail matches words, not substrings. `'%invoice%'` can miss
`einvoice2024`, and `'%nvoic%'` finds nothing. So text `LIKE` breaks the main rule.
- Default: translate it and show a warning.
- `--strict`: do not send text conditions to Gmail. Scan on the exact ones instead.

`size`: Google does not say that `larger:` measures a mail as `sizeEstimate` does. Hence the
room, which was enough on one real account, and `--strict` does not send it. A subquery of a `DELETE` treats it like text.

Also:
- Quote multi-word and special-character values, so a pattern cannot inject Gmail operators.
- Refuse a column next to an aggregate without `GROUP BY` (`SELECT address, count(*) FROM
  mail`). SQLite would show the address of one mail on a row that stands for all of them.
  Allowed with a single `min` or `max`, where SQLite takes the column from that mail.
- `%` in a value compared with `=` or `IN` gives a hint to use `LIKE`. It still runs.
- `"text"` in double quotes is text if nothing has that name, as in SQLite. If the query has
  other sources than `mail`, leave it to SQLite.
- SQLite `LIKE` ignores case only for ASCII. Handle č, ć, š, ž, đ and Cyrillic.
- `messages.list` leaves out Spam and Trash by default. Keep that.

## Delete safety

- Refuse `DELETE` without `WHERE`.
- Always preview: Gmail search, match count and sample rows. Then ask for confirmation,
  with No as the default.
- Freeze the message IDs at preview. Trash exactly those, never a re-run of the query.
- Refuse if a scan was cut short by a limit, because counts and `HAVING` would be wrong.
- Cap messages per statement (default 500, configurable).
- Refuse if a subquery, at any depth, sends Gmail a text or sender condition, unless
  `--strict`: with `NOT IN` or `HAVING` too few mails there can mean too many deleted.
- `batchModify` (up to 1,000 IDs) adds the `TRASH` label. Google's docs say `TRASH` can be
  applied by hand (checked in December 2026).
- Request only the `gmail.modify` scope. Google grants sending with it too, so the HTTP client
  (`guard` in `internal/gmail/client.go`) refuses everything but GET and a `batchModify` that
  only adds `TRASH`. Never widen it for sending.
- The token file records its scope, so a change of scope leads to a new sign-in.

## Auth

- The user supplies their own Google Cloud OAuth desktop client.
- Keep credentials and the token in the user config directory with mode 0600, never in
  the repo. Add them to `.gitignore`.
- The README describes Google's user type "Personal": only its creator can sign in, without test
  users, a warning or the 7 days (Google's docs, December 2026). It works with `gmail.modify`
  (tried on a real account in December 2026). A project cannot change to or from that type.
- `docs/setup/testing.md` describes the older way, "External" in "Testing" status. Refresh tokens
  then expire after 7 days, and only listed test users can sign in.

## Performance

- List returns only IDs, so every message needs its own fetch. Fetch concurrently with
  a limiter, and back off on 403 and 429 rate-limit errors.
- Quota (since May 2026): 6,000 units per user per minute. `messages.list` costs 5,
  `messages.get` 20, or 60 with the body, `batchModify` 50. So about 300 mails a minute, or
  100 with bodies, and 10,000 mails take over half an hour.
- The limiter allows 5,500 units in any 60 seconds, so small queries finish at once.
- Show progress and allow cancelling.

### Approximate counts

`internal/engine/quick.go`. A mail costs 20 units to read, but listing up to 500 mails of one
sender costs 5. So for a query that needs only `address`, `domain` or `id`, read a sample, list
the rest of those senders (`<search> from:"x"`), and repeat until that no longer pays.
- Gmail may put `my-news@x` with `news@x`. If both lists have a mail, the longer address wins,
  and a few mails of each large group are read to find senders hidden in it.
- Only if reading everything takes over a minute, and not with `--exact` or `--strict`.
- Only one plain `SELECT` from `mail`. Top-level conditions on `unread` and `date` are left to
  Gmail; those on `address` and `domain` are checked by SQLite. Anything else is read normally.
- This is the one exception to the rule that SQLite reapplies the full `WHERE`, so the result
  is marked approximate.
- Never for `DELETE` or a subquery. Mails picked in the TUI go through `Engine.Check`, which
  reads them and applies the full `WHERE`. `PreviewIDs` refuses mails that have not.
- The guessed addresses are not cached. The mails that were read are.

### Cache

One SQLite file per account in the user cache directory, mode 0600 (`internal/gmail/cache.go`).
SQLite, not DuckDB: the slow part is Gmail's quota, not the queries.
- Holds everything but `body` and `has_attachment`. Never store bodies.
- The search always runs live. The cache only saves `messages.get` calls, so it cannot hide
  or invent a match.
- Labels change, so `history.list` replays Gmail's change log before each statement. If the
  log no longer reaches back (404), list the IDs under each label instead.
- Mails are stored per batch of 20, so a cancelled query is not lost.
- Two running programs: a write only counts if the cache is still at the point in the log
  the writer started from.
- `--no-cache` turns it off. `--clear-cache` empties it and is refused with SQL or other flags. It
  does not delete the files, since a running mailsql could no longer write to them.
- `secure_delete` is on. A file from before that is cleaned once when opened (`cache.wipe`).

## Structure

```
cmd/mailsql/        entry point
internal/engine/    parse, translate, execute
internal/gmail/     live client
internal/fake/      fake mailbox for tests and --demo
internal/text/      text formatting shared by the CLI and the TUI
internal/tui/       Bubble Tea app
```

The engine depends on a small mailbox interface (list, fetch, trash), so the live and
fake versions are interchangeable. Keep UI code out of the engine: an MCP server may be
added later as another thin layer.

## TUI

```
+ SQL --------------------------------------------+
| SELECT sender, count(*) FROM mail WHERE unread  |
| GROUP BY sender ORDER BY 2 DESC                 |
+ Gmail: is:unread | 1,240 matches | fetching 62% +
| sender                    | count               |
| news@example.com          | 312                 |
+ Preview ----------------------------------------+
| selected mail, or mails behind the selected row |
+ F5 run | Enter open | Space mark | D trash | Q -+
```

The main feature is drill-down: group by sender, press Enter to see that sender's
mails, mark some, press D to trash them. Letter shortcuts must not fire while typing
in the SQL editor.

- `mailsql` without SQL opens it, with a query for the last 30 days of unread mail by
  address. The demo mails are too old for that, so `--demo` starts with all mail.
- While a word is typed in the editor, a list below it shows the columns that start with it.
  Up and Down choose, Enter or Tab takes the name, Esc closes the list. Without a list these
  keys work as usual. Not in quotes or comments (`internal/tui/complete.go`).
- Drill-down makes no Gmail call: the engine adds a hidden column with the message IDs
  behind each row. Not possible for joins, `DISTINCT` and `UNION`.
- A marks all mails in a list of mails. Not in a list of groups, where that is too much.
- D trashes the marked mails, or the row under the cursor if none are marked. It asks
  first and has the same limits as `DELETE`.
- Only one task uses the mailbox at a time. Esc cancels it, except while trashing.
- The bottom right corner shows the number of mails in the inbox and their size
  (`Mailbox.Inbox`). It is counted next to the running task, at the start and after each result
  or trashing. Gmail has no call for the size: list the inbox (5 units per 500 mails) and add up
  the cached sizes. Never read mails for it. `~` marks an estimate from the known sizes.

## Build order

1. Engine and fake mailbox, with tests for every translation rule.
2. CLI: `mailsql --demo "SELECT ..."` and `EXPLAIN` (Gmail search and API call count).
3. TUI on the fake mailbox.
4. Live client, read-only.
5. `DELETE` on live mail, tested first on a few messages the user chooses.

The fake mailbox matches words like Gmail does, not substrings, so tests do not
hide the `LIKE` problem.
