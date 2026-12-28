package gmail

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	api "google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/zlidime/mailsql/internal/engine"
)

// cache remembers mails on disk, without their bodies, because Gmail allows
// only about 300 reads a minute.
//
// Everything but the labels never changes. The labels are kept right with
// Gmail's change log: history is the point in that log up to which they have
// been brought up to date. The search itself always runs at Gmail, so the cache
// cannot hide a mail or show one that is gone.
type cache struct{ db *sql.DB }

const cacheVersion = 1

// CacheDir is where the cache files are kept.
func CacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "mailsql"), nil
}

// openCache opens the cache file of one account.
func openCache(dir, account string) (*cache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return openFile(filepath.Join(dir, url.PathEscape(strings.ToLower(account))+".db"))
}

func openFile(path string) (*cache, error) {
	// SQLite would create it readable for others.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(path),
		RawQuery: "_txlock=immediate&_pragma=busy_timeout(10000)&_pragma=secure_delete(on)&_pragma=temp_store(memory)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	c := &cache{db}
	if err := c.create(); err != nil {
		db.Close()
		return nil, fmt.Errorf("mail cache %s: %w (delete the file, or use --no-cache)", path, err)
	}
	c.wipe()
	return c, nil
}

// wipe removes, once per file, what mails deleted before secure_delete was
// turned on left behind. application_id says that it was done. If it fails, such
// as when another mailsql is busy with the file, the next start tries again.
func (c *cache) wipe() {
	var done int
	if err := c.db.QueryRow("PRAGMA application_id").Scan(&done); err != nil || done != 0 {
		return
	}
	if _, err := c.db.Exec("VACUUM"); err == nil {
		c.db.Exec("PRAGMA application_id = 1")
	}
}

// ClearCache empties the cache files of all accounts. It keeps the files, since
// a running mailsql could no longer write to a deleted one. The point in the change
// log can stay: it is as right for no mails as it was for many.
func ClearCache(dir string) error {
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, f := range files {
		path := filepath.Join(dir, f.Name())
		if filepath.Ext(path) != ".db" {
			continue
		}
		if err := clearFile(path); err != nil {
			return fmt.Errorf("clearing %s: %w", path, err)
		}
	}
	return nil
}

func clearFile(path string) error {
	c, err := openFile(path)
	var bad *sqlite.Error
	if errors.As(err, &bad) && (bad.Code()&0xff == sqlite3.SQLITE_NOTADB || bad.Code()&0xff == sqlite3.SQLITE_CORRUPT) {
		return os.Remove(path) // of no use to anyone
	}
	if err != nil {
		return err
	}
	defer c.db.Close()
	_, err = c.db.Exec("DELETE FROM mail; VACUUM")
	return err
}

func (c *cache) create() error {
	return c.tx(context.Background(), func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version == cacheVersion {
			return err
		}
		// Another version of mailsql made it. It is only a cache: start again.
		_, err := tx.Exec(fmt.Sprintf(`
			DROP TABLE IF EXISTS mail;
			DROP TABLE IF EXISTS state;
			CREATE TABLE mail (id TEXT PRIMARY KEY, thread_id TEXT NOT NULL, sender TEXT NOT NULL,
				recipient TEXT NOT NULL, subject TEXT NOT NULL, date INTEGER NOT NULL,
				size INTEGER NOT NULL, labels TEXT NOT NULL) WITHOUT ROWID;
			CREATE TABLE state (history INTEGER NOT NULL);
			INSERT INTO state VALUES (0);
			PRAGMA user_version = %d`, cacheVersion))
		return err
	})
}

func (c *cache) tx(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// history returns 0 for a new cache.
func (c *cache) history(ctx context.Context) (h uint64, err error) {
	err = c.db.QueryRowContext(ctx, "SELECT history FROM state").Scan(&h)
	return h, err
}

// errMoved says that another mailsql has moved the cache to a different point
// in the change log.
var errMoved = errors.New("the mail cache is in use by another mailsql")

// at runs do if the cache is still at this point in the change log.
func (c *cache) at(ctx context.Context, history uint64, do func(*sql.Tx) error) error {
	return c.tx(ctx, func(tx *sql.Tx) error {
		var h uint64
		if err := tx.QueryRowContext(ctx, "SELECT history FROM state").Scan(&h); err != nil {
			return err
		}
		if h != history {
			return errMoved
		}
		return do(tx)
	})
}

func jsonOf(v []string) string {
	if v == nil {
		v = []string{}
	}
	b, _ := json.Marshal(v) // cannot fail for strings
	return string(b)
}

// get returns the cached ones of these mails. Labels are IDs.
func (c *cache) get(ctx context.Context, ids []string) (map[string]*engine.Message, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT id, thread_id, sender, recipient, subject, date, size, labels
		FROM mail WHERE id IN (SELECT value FROM json_each(?))`, jsonOf(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*engine.Message{}
	for rows.Next() {
		m := &engine.Message{}
		var date int64
		var labels string
		if err := rows.Scan(&m.ID, &m.ThreadID, &m.Sender, &m.Recipient, &m.Subject, &date, &m.Size, &labels); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(labels), &m.Labels); err != nil {
			return nil, err
		}
		m.Date = time.UnixMilli(date)
		out[m.ID] = m
	}
	return out, rows.Err()
}

// size returns how many of these mails are cached, and their total size.
func (c *cache) size(ctx context.Context, ids []string) (n int, bytes int64, err error) {
	err = c.db.QueryRowContext(ctx, `SELECT count(*), coalesce(sum(size), 0)
		FROM mail WHERE id IN (SELECT value FROM json_each(?))`, jsonOf(ids)).Scan(&n, &bytes)
	return n, bytes, err
}

// put adds mails that were read after the given point in the change log.
func (c *cache) put(ctx context.Context, history uint64, mails []*engine.Message) error {
	return c.at(ctx, history, func(tx *sql.Tx) error {
		for _, m := range mails {
			if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO mail VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
				m.ID, m.ThreadID, m.Sender, m.Recipient, m.Subject, m.Date.UnixMilli(), m.Size, jsonOf(m.Labels)); err != nil {
				return err
			}
		}
		return nil
	})
}

// change is one entry of the change log.
type change struct {
	id      string
	add     []string
	remove  []string
	deleted bool
}

// apply repeats changes on the cached mails, in order. It does no harm to
// repeat one that a mail already had when it was read: after all of them, each
// label is as its last change left it.
func (c *cache) apply(ctx context.Context, from, to uint64, changes []change) error {
	return c.at(ctx, from, func(tx *sql.Tx) error {
		for _, ch := range changes {
			if ch.deleted {
				if _, err := tx.ExecContext(ctx, "DELETE FROM mail WHERE id = ?", ch.id); err != nil {
					return err
				}
				continue
			}
			var old string
			err := tx.QueryRowContext(ctx, "SELECT labels FROM mail WHERE id = ?", ch.id).Scan(&old)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			var labels []string
			if err := json.Unmarshal([]byte(old), &labels); err != nil {
				return err
			}
			drop := append(slices.Clone(ch.add), ch.remove...)
			labels = slices.DeleteFunc(labels, func(l string) bool { return slices.Contains(drop, l) })
			labels = append(labels, ch.add...)
			if _, err := tx.ExecContext(ctx, "UPDATE mail SET labels = ? WHERE id = ?", jsonOf(labels), ch.id); err != nil {
				return err
			}
		}
		return setHistory(ctx, tx, to)
	})
}

func setHistory(ctx context.Context, tx *sql.Tx, to uint64) error {
	if to > math.MaxInt64 {
		return fmt.Errorf("history ID %d overflows int64", to)
	}
	_, err := tx.ExecContext(ctx, "UPDATE state SET history = ?", int64(to))
	return err
}

// relabel replaces the labels of every cached mail.
func (c *cache) relabel(ctx context.Context, from, to uint64, labels map[string][]string) error {
	return c.at(ctx, from, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT id FROM mail")
		if err != nil {
			return err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, "UPDATE mail SET labels = ? WHERE id = ?", jsonOf(labels[id]), id); err != nil {
				return err
			}
		}
		return setHistory(ctx, tx, to)
	})
}

func (c *cache) empty(ctx context.Context) (empty bool, err error) {
	err = c.db.QueryRowContext(ctx, "SELECT NOT EXISTS (SELECT 1 FROM mail)").Scan(&empty)
	return empty, err
}

// sync brings the labels in the cache up to date.
func (c *Client) sync(ctx context.Context) error {
	for range 5 {
		from, err := c.cache.history(ctx)
		if err != nil {
			return err
		}
		to, changes, err := c.changes(ctx, from)
		var e *googleapi.Error
		switch {
		case from == 0, errors.As(err, &e) && e.Code == http.StatusNotFound:
			// A new cache, or one so old that the log no longer reaches back.
			if err = c.relabel(ctx, from); err == nil {
				continue // for what changed in the meantime
			}
		case err == nil:
			if err = c.cache.apply(ctx, from, to, changes); err == nil {
				c.history = to
				return nil
			}
		}
		if !errors.Is(err, errMoved) {
			return err
		}
	}
	return errMoved
}

// changes reads the change log from a point on.
func (c *Client) changes(ctx context.Context, from uint64) (to uint64, out []change, err error) {
	if from == 0 {
		return 0, nil, nil
	}
	page := ""
	for {
		call := c.svc.Users.History.List(user).StartHistoryId(from).MaxResults(500).
			HistoryTypes("labelAdded", "labelRemoved", "messageDeleted").Context(ctx)
		if page != "" {
			call.PageToken(page)
		}
		r, err := do(ctx, c, 2, func() (*api.ListHistoryResponse, error) { return call.Do() })
		if err != nil {
			return 0, nil, err
		}
		if to == 0 {
			// Later pages may give a later point, with changes that no page had.
			to = max(from, r.HistoryId)
		}
		for _, h := range r.History {
			for _, x := range h.LabelsAdded {
				out = append(out, change{id: x.Message.Id, add: x.LabelIds})
			}
			for _, x := range h.LabelsRemoved {
				out = append(out, change{id: x.Message.Id, remove: x.LabelIds})
			}
			for _, x := range h.MessagesDeleted {
				out = append(out, change{id: x.Message.Id, deleted: true})
			}
		}
		if page = r.NextPageToken; page == "" {
			return to, out, nil
		}
	}
}

// relabel starts from the present: it lists the mails under each label, which
// costs far less than reading every cached mail again.
func (c *Client) relabel(ctx context.Context, from uint64) error {
	p, err := c.profile(ctx)
	if err != nil {
		return err
	}
	labels := map[string][]string{}
	empty, err := c.cache.empty(ctx)
	if err != nil {
		return err
	}
	if !empty {
		names, err := c.labelNames(ctx)
		if err != nil {
			return err
		}
		for label := range names {
			ids, _, err := c.list(ctx, 0, func(call *api.UsersMessagesListCall) {
				call.LabelIds(label).IncludeSpamTrash(true)
			})
			if err != nil {
				return err
			}
			for _, id := range ids {
				labels[id] = append(labels[id], label)
			}
		}
	}
	return c.cache.relabel(ctx, from, p.HistoryId, labels)
}

func (c *Client) profile(ctx context.Context) (*api.Profile, error) {
	return do(ctx, c, 1, func() (*api.Profile, error) {
		return c.svc.Users.GetProfile(user).Context(ctx).Do()
	})
}
