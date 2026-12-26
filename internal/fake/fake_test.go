package fake

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestSearch(t *testing.T) {
	at := time.Unix(1000, 0)
	b := &Mailbox{Messages: []Message{
		{ID: "a", From: "Vlada <vlada@firma.example>", To: "me@x.com", Subject: "Hello there", Body: "the invoice, please", Date: at.Add(3 * time.Second), Labels: []string{"UNREAD"}},
		{ID: "b", From: "Ana <ana@x.com>", Cc: "me@x.com", Body: "einvoice2024", Date: at, Attachment: true},
		{ID: "s", Body: "invoice", Date: at, Labels: []string{"SPAM"}},
		{ID: "t", Body: "invoice", Date: at, Labels: []string{"TRASH"}},
	}}
	for search, want := range map[string]string{
		"": "a b", "invoice": "a", "INVOICE": "a", "nvoic": "", "einvoice2024": "b",
		"from:vlada": "a", "from:vlad": "", `from:"@firma.example"`: "a", "subject:invoice": "",
		`"hello there"`: "a", `"there hello"`: "", "to:me": "a", "cc:me": "b", "vlada": "a",
		"is:unread": "a", "-is:unread": "b", "has:attachment": "b",
		"after:1000": "a", "before:1000": "", "before:1001": "b",
		"{is:unread has:attachment}": "a b", "is:unread has:attachment": "",
		"{(is:unread invoice) from:ana}": "a b",
	} {
		ids, _, err := b.List(context.Background(), search, 0)
		if got := strings.Join(ids, " "); err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", search, got, err, want)
		}
	}
	for _, bad := range []string{"a OR b", "in:trash", "{a", "a)", `"a`, "- a", "from:", "is:read"} {
		if _, _, err := b.List(context.Background(), bad, 0); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if ids, more, _ := b.List(context.Background(), "", 1); len(ids) != 1 || !more {
		t.Error("limit ignored")
	}
}
