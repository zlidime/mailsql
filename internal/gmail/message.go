package gmail

import (
	"encoding/base64"
	"io"
	"mime"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
	api "google.golang.org/api/gmail/v1"

	"github.com/zlidime/mailsql/internal/engine"
)

// convert leaves the labels as IDs.
func convert(r *api.Message) engine.Message {
	m := engine.Message{ID: r.Id, ThreadID: r.ThreadId, Size: r.SizeEstimate,
		Date: time.UnixMilli(r.InternalDate), Labels: r.LabelIds}
	if r.Payload == nil {
		return m
	}
	m.Sender = addresses(header(r.Payload, "From"))
	m.Subject = decode(header(r.Payload, "Subject"))
	var to []string
	for _, name := range []string{"To", "Cc", "Bcc"} {
		if a := addresses(header(r.Payload, name)); a != "" {
			to = append(to, a)
		}
	}
	m.Recipient = strings.Join(to, ", ")
	return m
}

func header(p *api.MessagePart, name string) string {
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

var words = &mime.WordDecoder{CharsetReader: func(cs string, r io.Reader) (io.Reader, error) {
	return charset.NewReaderLabel(cs, r)
}}

// decode resolves =?...?= sequences, in case Gmail left any.
func decode(s string) string {
	if d, err := words.DecodeHeader(s); err == nil {
		return d
	}
	return s
}

// addresses writes an address header in one form, "Name <address>", so that the
// same sender is always the same value whatever quoting the mail used.
func addresses(s string) string {
	list, err := (&mail.AddressParser{WordDecoder: words}).ParseList(s)
	if err != nil {
		return decode(s) // not a valid header, but still worth showing
	}
	var out []string
	for _, a := range list {
		if name := strings.TrimSpace(a.Name); name != "" && name != a.Address {
			out = append(out, name+" <"+a.Address+">")
		} else {
			out = append(out, a.Address)
		}
	}
	return strings.Join(out, ", ")
}

// bodyText returns the text of a mail: the plain version if there is one,
// otherwise the HTML version as text. load fetches a text stored separately.
func bodyText(p *api.MessagePart, load func(id string) (string, error)) (string, error) {
	if p == nil || p.Filename != "" {
		return "", nil // an attachment
	}
	kind := strings.ToLower(p.MimeType)
	if len(p.Parts) == 0 {
		if kind != "text/plain" && kind != "text/html" || p.Body == nil {
			return "", nil
		}
		data := p.Body.Data
		if data == "" && p.Body.AttachmentId != "" {
			var err error
			if data, err = load(p.Body.AttachmentId); err != nil {
				return "", err
			}
		}
		s := toUTF8(data, header(p, "Content-Type"))
		if kind == "text/html" {
			s = htmlText(s)
		}
		return s, nil
	}
	parts := p.Parts
	if kind == "multipart/alternative" {
		// The same text in several versions: put the plain one first.
		parts = nil
		for _, plain := range []bool{true, false} {
			for _, x := range p.Parts {
				if strings.EqualFold(x.MimeType, "text/plain") == plain {
					parts = append(parts, x)
				}
			}
		}
	}
	var out []string
	for _, x := range parts {
		s, err := bodyText(x, load)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(s) == "" {
			continue
		}
		out = append(out, s)
		if kind == "multipart/alternative" {
			break
		}
	}
	return strings.Join(out, "\n"), nil
}

func toUTF8(data, contentType string) string {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(data, "="))
	if err != nil {
		return ""
	}
	if !utf8.Valid(b) {
		_, params, _ := mime.ParseMediaType(contentType)
		if r, err := charset.NewReaderLabel(params["charset"], strings.NewReader(string(b))); err == nil {
			if d, err := io.ReadAll(r); err == nil {
				b = d
			}
		}
	}
	return strings.ToValidUTF8(string(b), "\uFFFD")
}

// htmlText returns the visible text of an HTML mail.
func htmlText(s string) string {
	var b strings.Builder
	hidden := 0 // depth of elements that are not shown
	z := html.NewTokenizer(strings.NewReader(s))
	for {
		kind := z.Next()
		switch kind {
		case html.ErrorToken:
			var lines []string
			for _, l := range strings.Split(b.String(), "\n") {
				l = strings.Join(strings.Fields(l), " ")
				if l != "" || len(lines) > 0 && lines[len(lines)-1] != "" {
					lines = append(lines, l)
				}
			}
			return strings.TrimSpace(strings.Join(lines, "\n"))
		case html.TextToken:
			if hidden == 0 {
				// A line break in the source is only a space.
				b.WriteString(strings.NewReplacer("\n", " ", "\r", " ").Replace(string(z.Text())))
			}
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "script", "style", "title":
				if kind == html.StartTagToken {
					hidden++
				} else if kind == html.EndTagToken {
					hidden = max(0, hidden-1)
				}
			case "br", "p", "div", "tr", "table", "li", "ul", "ol", "blockquote", "hr",
				"h1", "h2", "h3", "h4", "h5", "h6", "section", "article", "header", "footer":
				b.WriteByte('\n')
			case "td", "th":
				b.WriteByte(' ')
			}
		}
	}
}
