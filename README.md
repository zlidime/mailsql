# mailsql

Query and clean up Gmail with SQL, in the terminal.

![Counting unread mail by sender, then moving one sender's mails to Trash](docs/demo.gif)

```sql
SELECT address, count(*) FROM mail WHERE unread GROUP BY address ORDER BY 2 DESC;

DELETE FROM mail WHERE domain = 'shop.example' AND date < '2024-01-01';
```

- **Live:** it turns SQL into Gmail searches, and SQLite does the grouping and sorting.
- **Careful:** `DELETE` shows what matches, asks first, and only moves mail to Trash.
- **Never sends mail:** it refuses every request to Gmail except reading and moving to Trash.

## Try it

You need [Go](https://go.dev/dl/). The demo uses a made-up mailbox and needs no Google account.

```sh
go install github.com/zlidime/mailsql/cmd/mailsql@latest
mailsql --demo
```

If the shell does not find `mailsql`, add `$(go env GOPATH)/bin` to your `PATH`.

For your own mail, [set up Gmail](#set-up-gmail) first. That takes some clicking in Google
Cloud. Then run `mailsql` for the full-screen interface, or give it a query:

```sh
mailsql "SELECT date, sender, subject FROM mail WHERE subject LIKE '%invoice%'"
```

This is a young project, tried on one real mailbox so far.

## Full-screen interface

| Key | What it does |
|---|---|
| F5 | run the query |
| Enter | open a group to see its mails, or a mail to read it |
| Space, A | mark one row, or all mails in a list of mails |
| D | move the marked mails to Trash, after asking |
| Esc | go back, or cancel a running query |
| Tab | switch between the SQL and the result |
| Q | quit, from the result |

While you type a column name in the full-screen interface, a list of the names that match opens
below it. Choose with ↑ and ↓, and take one with Enter or Tab. Esc closes the list.

The bottom right corner of the full-screen interface shows how many mails are in the inbox and
their size. Archived mail does not count. Gmail does not tell the size, so mailsql adds up the
mails it has read before. If it has not read all of them, it estimates the rest and shows `~`.
With fewer than 100 known sizes, or with `--no-cache`, it shows only the number of mails.

## Deleting

```sh
mailsql "DELETE FROM mail WHERE domain = 'shop.example' AND date < '2024-01-01'"
```

`DELETE` moves mail to Trash, where Gmail keeps it for 30 days. It never deletes for good.
It first shows how many mails match and the newest five, and moves them only if you type `y`.

- It refuses to move more than 500 mails at once. Change that with `--max-delete`.
- It needs a `WHERE`, and it refuses if `--max-scan` cut the search short.
- If a subquery searches for text or a sender, with `LIKE`, `=` or `IN`, it needs `--strict`.
  Gmail could miss a mail there, and the wrong mails would then be picked. `--strict` reads
  more mail, so it is slower.
- To get mails back, open Trash in Gmail, select them and move them to the inbox.

## Set up Gmail

mailsql signs in with a Google app of your own, so nobody else is involved. It is free, and
needs neither a credit card nor approval from Google. Use the Google account whose mail you want
to query, and stay in the same project all the way.

**1. Create a project.** Open <https://console.cloud.google.com/projectcreate>, call it
`mailsql` and choose "Create". Then check that its name is selected at the top of the page.

**2. Turn on the Gmail API.** Open
<https://console.cloud.google.com/apis/library/gmail.googleapis.com> and choose "Enable".

**3. Describe the app.** Open <https://console.cloud.google.com/auth/branding> and choose
"Get started". Then:
- App name: `mailsql`. Support email: your own address.
- Audience: "External". "Internal" only works with Google Workspace.
- Contact information: your own address.
- Agree to Google's policy and choose "Create".

Afterwards the page looks like this. The rest of it, such as the logo and the links, can stay
empty.

<img src="docs/setup/branding.png" width="560" alt="The Branding page, with the app name mailsql and a support email">

**4. Add yourself as a test user.** Open <https://console.cloud.google.com/auth/audience>,
choose "Add users" under "Test users", and enter your own Gmail address. Without this, Google
refuses the sign-in.

<img src="docs/setup/audience.png" width="560" alt="The Audience page: status Testing, user type External, and the button Add users">

"Publish app" may be grey, as it is here. That is fine: leave the status at "Testing". Google
then asks you to sign in again every 7 days.

**5. Create the key file.** Open <https://console.cloud.google.com/auth/clients>, choose
"Create client", then the application type "Desktop app", and "Create". Download the JSON file
right away, because Google may not offer it again later.

**6. Put the file in place.** On Linux, with the name of your file:

```sh
mkdir -p ~/.config/mailsql
mv ~/Downloads/client_secret_*.json ~/.config/mailsql/credentials.json
```

On macOS the folder is `~/Library/Application Support/mailsql/`. The file is a key to your app,
so do not share it.

**7. Sign in.** This opens your browser and then shows what a query would cost. It changes
nothing in your mail:

```sh
mailsql "EXPLAIN SELECT * FROM mail WHERE unread"
```

Google warns that it has not verified the app. It is your own app, so continue (this may be
under "Advanced"), and allow the access it asks for.

| If this happens | Try this |
|---|---|
| "Access blocked" or "access_denied" | Add the address you sign in with under "Test users" (step 4). |
| The Gmail API "has not been used" or "is disabled" | Turn it on in the same project (step 2), then wait a few minutes. |
| "no Google credentials at ..." | The file is missing, or has another name (step 6). |

Google also has a simpler type of app for one person, called
[Personal](https://support.google.com/cloud/answer/15544987), without test users or the 7 days.
It has not been tried with mailsql yet.

mailsql asks for the access `gmail.modify`, the least that allows moving mail to Trash.
Google's page says that this includes sending mail. mailsql has no code for that, and
refuses any request to Gmail other than reading and moving to Trash. The sign-in is kept in
`token.json` next to the credentials, and only you can read either file. To use another
account, delete `token.json`. To withdraw access, go to
<https://myaccount.google.com/connections>.

## Columns

`id, thread_id, sender, address, domain, recipient, subject, date, labels, size, unread,
has_attachment, body`

`sender` includes the name: `Ana <ana@mail.example>`. `address` is `ana@mail.example` and
`domain` is `mail.example`, so group by those to count a sender that uses several names, or
a company that uses several addresses. A subdomain is a domain of its own.

## Searching text

Gmail finds whole words. `body LIKE '%invoice%'` can miss a mail that only says
`einvoice2024`. mailsql warns when that can happen. `--strict` avoids it by reading more
mail and checking the text itself.

## Speed

Gmail limits how much one user can read: about 300 mails a minute, or 100 a minute if the
query uses `body` (`SELECT *` does). The first minute's worth comes at once. So:

- Put `EXPLAIN` in front of a query to see what it costs. That itself is quick.
- Narrow the query with `sender`, `address`, `domain`, `subject`, `date`, `unread` or
  `has_attachment`. Those go into the Gmail search.
- A query stops at 10,000 mails per search. Change that with `--max-scan`.

A query that needs only `address` or `domain`, such as a count by sender, is much faster.
mailsql reads a few mails of each sender and lets Gmail find the others. It does this when reading
every mail would take over a minute, the query has one plain `SELECT` from `mail`, and the
other conditions are only about `unread` and `date`. A plain `count(*)` with such conditions
works the same way.

The result is then approximate, and mailsql says so: Gmail can count a mail for a similar
address, and a mail on the very second of a date can be off. `--exact` reads every mail
instead. In the full-screen interface, mails are always read and checked before they are
listed or moved to Trash. `DELETE` never uses this.

## Cache

mailsql remembers the mails it has read, so that running a query again is quick. It keeps
sender, recipient, subject, date, size and labels in `~/.cache/mailsql/` (on macOS
`~/Library/Caches/mailsql/`), one file per account, which only you can read. It never
keeps bodies, so queries that use `body` stay slow.

The search itself always runs at Gmail, and labels and unread marks are brought up to date
before each query. If you stop a long query, the next run goes on from there. You can
delete the files at any time. `--no-cache` neither uses nor writes them.

## How it was built

AI coding agents wrote the code, and reviewed each other's work. A person set the rules and
tried it on real mail. [CLAUDE.md](CLAUDE.md) has the design and the rules,
[AGENTS.md](AGENTS.md) the notes the agents leave for each other.

## License

[MIT](LICENSE)
