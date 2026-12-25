package engine

import (
	"context"
	"slices"
	"time"
)

// Mailbox is what the engine needs from Gmail. The live client and the fake
// mailbox both implement it.
type Mailbox interface {
	// List returns the IDs matching a Gmail search, newest first, leaving out
	// Spam and Trash. If limit > 0 it returns at most limit IDs, and more
	// reports whether others were left out.
	List(ctx context.Context, search string, limit int) (ids []string, more bool, err error)
	// Fetch returns the messages with these IDs. Messages that no longer exist
	// are left out. Body is only filled in when body is true.
	Fetch(ctx context.Context, ids []string, body bool) ([]Message, error)
	// Cached returns the ones of these IDs that Fetch can return, without a
	// body, at no cost.
	Cached(ctx context.Context, ids []string) ([]string, error)
	// Trash moves exactly these messages to Trash.
	Trash(ctx context.Context, ids []string) error
}

// Message is one mail as fetched. It does not say whether there are
// attachments, because Gmail's metadata format does not: the engine finds that
// out with a second List.
type Message struct {
	ID        string
	ThreadID  string
	Sender    string // decoded From header: "Name <address>"
	Recipient string // decoded To, Cc and Bcc addresses, joined with ", "
	Subject   string
	Date      time.Time
	Labels    []string
	Size      int64
	Body      string
}

// Gmail's price list, in quota units, as of December 2026:
// https://developers.google.com/workspace/gmail/api/reference/quota
const (
	UnitsPerMinute  = 5500 // Gmail allows a user 6,000; this leaves some room
	ListUnits       = 5
	GetUnits        = 20
	GetBodyUnits    = 60
	AttachmentUnits = 20
)

// ReadTime estimates how long Gmail's quota makes it take to read this many
// messages without and with their bodies.
func ReadTime(gets, bodyGets int) time.Duration {
	units := gets*GetUnits + bodyGets*GetBodyUnits
	// A minute's worth can be used at once, then the next minute has to come.
	return time.Duration(max(0, units-1)/UnitsPerMinute) * time.Minute
}

func (m Message) unread() bool { return slices.Contains(m.Labels, "UNREAD") }
