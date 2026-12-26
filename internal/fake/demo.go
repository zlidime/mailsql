package fake

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"time"
)

// Demo returns the mailbox behind --demo. It is the same on every run.
func Demo() *Mailbox {
	const me = "Demo User <demo@example.com>"
	senders := []struct {
		from       string
		count      int
		firstYear  int
		years      int
		unread     float64
		attachment float64
		subjects   []string
		body       string
	}{
		{"Daily Deals <deals@shop.example>", 260, 2022, 2, 0.9, 0,
			[]string{"Today only: 40% off", "Your weekend deals", "Last chance to save"},
			"Big discounts on everything in the shop. Unsubscribe at any time."},
		{"Tech Weekly <news@techweekly.example>", 180, 2022, 4, 0.6, 0,
			[]string{"This week in tech", "Ten links worth reading"},
			"The most interesting stories of the week, picked by our editors."},
		{"GitHub <notifications@github.example>", 150, 2023, 3, 0.3, 0,
			[]string{"[mailsql] New issue opened", "[mailsql] Build failed"},
			"You are receiving this because you are subscribed to this thread."},
		{"Vlada Petrović <vlada@firma.example>", 40, 2023, 3, 0.1, 0.5,
			[]string{"Invoice for last month", "Lunch on Friday?", "Contract draft"},
			""},
		{"Јелена Николић <jelena@skola.example>", 25, 2024, 2, 0.2, 0.3,
			[]string{"Распоред за јесен", "Рачун за курс"},
			"Здраво, у прилогу је све што треба. Поздрав, Јелена"},
		{"Hosting Billing <billing@host.example>", 36, 2023, 3, 0.2, 1,
			[]string{"Your invoice is ready"},
			"Your monthly invoice is attached. Thank you for your business."},
	}
	bodies := map[string]string{
		"Invoice for last month": "Hi, the invoice for last month is attached. Can you pay it by Friday?",
		"Lunch on Friday?":       "Are you free for lunch on Friday? The usual place at noon.",
		"Contract draft":         "Here is the contract draft. Tell me what you think.",
	}

	rnd := rand.New(rand.NewPCG(1, 2))
	b := &Mailbox{}
	for _, s := range senders {
		start := time.Date(s.firstYear, 1, 1, 8, 0, 0, 0, time.UTC)
		span := time.Date(s.firstYear+s.years, 1, 1, 0, 0, 0, 0, time.UTC).Sub(start) - 48*time.Hour
		for i := range s.count {
			subject := s.subjects[i%len(s.subjects)]
			body := s.body
			if body == "" {
				body = bodies[subject]
			}
			m := Message{
				From: s.from, To: me, Subject: subject, Body: body,
				Date:   start.Add(span / time.Duration(s.count) * time.Duration(i)).Add(time.Duration(rnd.IntN(36000)) * time.Second),
				Labels: []string{"INBOX"},
				Size:   int64(2000 + rnd.IntN(30000)),
			}
			if rnd.Float64() < s.unread {
				m.Labels = append(m.Labels, "UNREAD")
			}
			if rnd.Float64() < s.attachment {
				m.Attachment = true
				m.Size += int64(100_000 + rnd.IntN(2_000_000))
			}
			b.Messages = append(b.Messages, m)
		}
	}
	slices.SortStableFunc(b.Messages, func(x, y Message) int { return x.Date.Compare(y.Date) })
	for i := range b.Messages {
		b.Messages[i].ID = fmt.Sprintf("demo%04d", i+1)
		b.Messages[i].ThreadID = b.Messages[i].ID
	}
	return b
}
