package rss

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/html/charset"
)

// item is one entry of a feed, as a chat is told of it.
type item struct {
	id       string    // the guid, Atom id, link or title, hashed: what the bot remembers it by
	title    string    // plain text
	link     string    // the page, or the media where there is no page; "" if neither is http(s)
	duration string    // a podcast episode's length, such as "1:02:05"; "" if none
	when     time.Time // when it was published; zero if the feed doesn't say
}

// parsed is a feed as read: its title, its site's page, and its items in
// the feed's order.
type parsed struct {
	title, site string
	items       []item
}

// rawLink is a <link>: RSS's text, or Atom's href and rel.
type rawLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Text string `xml:",chardata"`
}

// rawItem is an RSS <item> or an Atom <entry>; tags match in any namespace,
// so <itunes:duration> is Duration and <dc:date> Date.
type rawItem struct {
	Title     string    `xml:"title"`
	Links     []rawLink `xml:"link"`
	GUID      string    `xml:"guid"`
	ID        string    `xml:"id"`
	PubDate   string    `xml:"pubDate"`
	Published string    `xml:"published"`
	Updated   string    `xml:"updated"`
	Date      string    `xml:"date"`
	Duration  string    `xml:"duration"`
	Enclosure struct {
		URL string `xml:"url,attr"`
	} `xml:"enclosure"`
}

// rawFeed is RSS 2.0 (items in its channel), RSS 1.0 (items beside it) or
// Atom (entries at the top).
type rawFeed struct {
	XMLName xml.Name
	Channel struct {
		Title string    `xml:"title"`
		Links []rawLink `xml:"link"`
		Items []rawItem `xml:"item"`
	} `xml:"channel"`
	Items   []rawItem `xml:"item"`
	Title   string    `xml:"title"`
	Links   []rawLink `xml:"link"`
	Entries []rawItem `xml:"entry"`
}

// errNotFeed is a document that isn't RSS or Atom.
var errNotFeed = errors.New("not an RSS or Atom feed")

// parse reads an RSS or Atom document, in any charset it declares, and
// forgiving of the HTML entities and loose markup feeds often have.
func parse(body []byte) (parsed, error) {
	d := xml.NewDecoder(bytes.NewReader(body))
	d.CharsetReader = charset.NewReaderLabel
	d.Strict = false
	d.Entity = xml.HTMLEntity
	var f rawFeed
	if err := d.Decode(&f); err != nil {
		return parsed{}, errNotFeed
	}
	var p parsed
	var raw []rawItem
	switch strings.ToLower(f.XMLName.Local) {
	case "rss", "rdf":
		p.title, p.site = f.Channel.Title, pageLink(f.Channel.Links)
		raw = append(slices.Clip(f.Channel.Items), f.Items...)
	case "feed":
		p.title, p.site = f.Title, pageLink(f.Links)
		raw = f.Entries
	default:
		return parsed{}, errNotFeed
	}
	p.title = plain(p.title)
	for _, r := range raw {
		if it, ok := r.item(); ok {
			p.items = append(p.items, it)
		}
	}
	return p, nil
}

// item is r as a chat is told of it; ok is false for one with nothing to
// know it by.
func (r rawItem) item() (item, bool) {
	link := pageLink(r.Links)
	if link == "" && web(strings.TrimSpace(r.Enclosure.URL)) {
		link = strings.TrimSpace(r.Enclosure.URL)
	}
	it := item{title: plain(r.Title), link: link, duration: duration(r.Duration)}
	for _, s := range []string{r.PubDate, r.Published, r.Date, r.Updated} {
		if t, ok := date(s); ok {
			it.when = t
			break
		}
	}
	key := ""
	for _, s := range []string{r.GUID, r.ID, link, it.title} {
		if s = strings.TrimSpace(s); s != "" {
			key = s
			break
		}
	}
	if key == "" {
		return item{}, false
	}
	sum := sha256.Sum256([]byte(key))
	it.id = hex.EncodeToString(sum[:12])
	if it.title == "" {
		it.title = "Untitled"
	}
	return it, true
}

// pageLink is the page among links: RSS's text, or Atom's alternate (or
// unnamed) href; "" if none is an http(s) URL.
func pageLink(links []rawLink) string {
	for _, l := range links {
		if s := strings.TrimSpace(l.Text); web(s) {
			return s
		}
		if s := strings.TrimSpace(l.Href); (l.Rel == "" || l.Rel == "alternate") && web(s) {
			return s
		}
	}
	return ""
}

// web reports whether s is an http or https URL.
func web(s string) bool {
	l := strings.ToLower(s)
	return strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://")
}

// tags are HTML tags, which titles sometimes carry.
var tags = regexp.MustCompile(`<[^>]*>`)

// plain is s as one line of plain text: tags dropped, entities decoded,
// spaces collapsed.
func plain(s string) string {
	return strings.Join(strings.Fields(html.UnescapeString(tags.ReplaceAllString(s, " "))), " ")
}

// clockLike is a podcast's duration as hours, minutes and seconds.
var clockLike = regexp.MustCompile(`^\d{1,2}(:\d{2}){1,2}$`)

// duration is an episode's length as the feed gives it, in seconds or
// h:mm:ss, as "1:02:05" or "58:10"; "" for anything else, or none.
func duration(s string) string {
	s = strings.TrimSpace(s)
	if clockLike.MatchString(s) {
		return strings.TrimPrefix(s, "0")
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' || n > 1e7 {
			return ""
		}
		n = n*10 + int(r-'0')
	}
	if s == "" || n == 0 {
		return ""
	}
	h, m, sec := n/3600, n%3600/60, n%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, sec)
	}
	return fmt.Sprintf("%d:%02d", m, sec)
}

// dateLayouts are the date forms feeds use besides RFC 822 (RSS) and RFC
// 3339 (Atom).
var dateLayouts = []string{time.RFC3339, time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02",
	time.RFC1123Z, time.RFC1123, "Mon, 2 Jan 2006 15:04:05 MST", "Mon, 2 Jan 2006 15:04:05 -0700", "2 Jan 2006 15:04:05 -0700"}

// date reads a feed's date; ok is false for none, or one it can't read.
func date(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := mail.ParseDate(s); err == nil {
		return t, true
	}
	for _, l := range dateLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
