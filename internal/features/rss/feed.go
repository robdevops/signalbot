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
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html/charset"
)

// maxListed is how many of a feed's items are read: its newest, by date
// where it gives them, else its first, as feeds list the newest first.
const maxListed = 300

// item is one entry of a feed, as a chat is told of it.
type item struct {
	id       string    // the guid, Atom id, link or title, hashed: what the bot remembers it by
	title    string    // plain text
	link     string    // the page, or the media where there is no page; "" if neither is http(s)
	duration string    // a podcast episode's length, such as "1:02:05"; "" if none
	when     time.Time // when it was published; zero if the feed doesn't say
}

// parsed is a feed as read: its title, its site's page, and its items, at
// most maxListed, newest first where it dates them.
type parsed struct {
	title, site string
	items       []item
}

// rawText is an element's text: its character data, or for one whose text
// is in elements inside it (Atom's type="xhtml"), its inner XML.
type rawText struct {
	XMLName xml.Name
	Text    string `xml:",chardata"`
	Inner   string `xml:",innerxml"`
}

// rawLink is a <link>: RSS's text, or Atom's href and rel.
type rawLink struct {
	XMLName xml.Name
	Href    string `xml:"href,attr"`
	Rel     string `xml:"rel,attr"`
	Text    string `xml:",chardata"`
}

// rawItem is an RSS <item> or an Atom <entry>. Tags match in any
// namespace, so <itunes:duration> is Duration and <dc:date> Date; a title
// or link of another namespace (<itunes:title>, <atom:link rel="self">)
// is told apart by the namespace kept with it.
type rawItem struct {
	Titles []rawText `xml:"title"`
	Links  []rawLink `xml:"link"`
	GUID   struct {
		Text      string `xml:",chardata"`
		PermaLink string `xml:"isPermaLink,attr"`
	} `xml:"guid"`
	ID        string `xml:"id"`
	PubDate   string `xml:"pubDate"`
	Published string `xml:"published"`
	Updated   string `xml:"updated"`
	Date      string `xml:"date"`
	Duration  string `xml:"duration"`
	Enclosure struct {
		URL string `xml:"url,attr"`
	} `xml:"enclosure"`
}

// rawFeed is RSS 2.0 (items in its channel), RSS 1.0 (items beside it) or
// Atom (entries at the top).
type rawFeed struct {
	XMLName xml.Name
	Channel struct {
		Titles []rawText `xml:"title"`
		Links  []rawLink `xml:"link"`
		Items  []rawItem `xml:"item"`
	} `xml:"channel"`
	Items   []rawItem `xml:"item"`
	Titles  []rawText `xml:"title"`
	Links   []rawLink `xml:"link"`
	Entries []rawItem `xml:"entry"`
}

// own are the namespaces of a feed's own elements: none (RSS 2.0), RSS
// 1.0's and Atom's. Another's title or link (iTunes', Media RSS', an
// atom:link in RSS) is the feed's only where it has none of its own.
var own = map[string]bool{"": true, "http://purl.org/rss/1.0/": true, "http://my.netscape.com/rdf/simple/0.9/": true,
	"http://www.w3.org/2005/Atom": true}

// errNotFeed is a document that isn't RSS or Atom.
var errNotFeed = errors.New("not an RSS or Atom feed")

// parse reads an RSS or Atom document, in any charset it declares, and
// forgiving of the HTML entities and loose markup feeds often have. A
// relative link is read against base, the feed's own URL.
func parse(body []byte, base *url.URL) (parsed, error) {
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
		p.title, p.site = title(f.Channel.Titles), pageLink(f.Channel.Links, base)
		raw = append(slices.Clip(f.Channel.Items), f.Items...)
	case "feed":
		p.title, p.site = title(f.Titles), pageLink(f.Links, base)
		raw = f.Entries
	default:
		return parsed{}, errNotFeed
	}
	for _, r := range raw {
		if it, ok := r.item(base); ok {
			p.items = append(p.items, it)
		}
	}
	// Newest first where dated (an undated item keeps its place among the
	// undated, after the dated), and only the newest maxListed.
	slices.SortStableFunc(p.items, func(a, b item) int { return b.when.Compare(a.when) })
	p.items = p.items[:min(len(p.items), maxListed)]
	return p, nil
}

// item is r as a chat is told of it; ok is false for one with nothing to
// know it by.
func (r rawItem) item(base *url.URL) (item, bool) {
	link := pageLink(r.Links, base)
	if g := strings.TrimSpace(r.GUID.Text); link == "" && web(g) && !strings.EqualFold(r.GUID.PermaLink, "false") {
		link = resolve(g, nil) // a guid that is a web address is the item's page, unless it says otherwise
	}
	if link == "" {
		link = resolve(strings.TrimSpace(r.Enclosure.URL), base)
	}
	it := item{title: title(r.Titles), link: link, duration: duration(r.Duration)}
	for _, s := range []string{r.PubDate, r.Published, r.Date, r.Updated} {
		if t, ok := date(s); ok {
			it.when = t
			break
		}
	}
	key := ""
	for _, s := range []string{r.GUID.Text, r.ID, link, it.title} {
		if s = strings.TrimSpace(s); s != "" {
			key = s
			break
		}
	}
	if key == "" {
		return item{}, false
	}
	sum := sha256.Sum256([]byte(key))
	it.id = hex.EncodeToString(sum[:8])
	if it.title == "" {
		it.title = "Untitled"
	}
	return it, true
}

// title is the text of the feed's own title among ts, else of the first.
func title(ts []rawText) string {
	i := slices.IndexFunc(ts, func(t rawText) bool { return own[t.XMLName.Space] })
	if i < 0 {
		if len(ts) == 0 {
			return ""
		}
		i = 0
	}
	if s := plain(ts[i].Text); s != "" {
		return s
	}
	return plain(html.UnescapeString(tags.ReplaceAllString(ts[i].Inner, " ")))
}

// pageLink is the page among links: the feed's own RSS link's text, or an
// Atom alternate (or unnamed) href, resolved against base; "" if none is
// an http(s) URL.
func pageLink(links []rawLink, base *url.URL) string {
	for _, l := range links {
		if !own[l.XMLName.Space] {
			continue // an atom:link rel="self" in RSS, say
		}
		if s := resolve(strings.TrimSpace(l.Text), base); s != "" {
			return s
		}
		if l.Rel == "" || l.Rel == "alternate" {
			if s := resolve(strings.TrimSpace(l.Href), base); s != "" {
				return s
			}
		}
	}
	return ""
}

// resolve is s read against base, if it is then an http(s) URL; "" if not.
func resolve(s string, base *url.URL) string {
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	if base != nil {
		u = base.ResolveReference(u)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.String()
}

// web reports whether s is an http or https URL.
func web(s string) bool {
	l := strings.ToLower(s)
	return strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://")
}

// tags are HTML tags, which titles sometimes carry, escaped or in CDATA.
var tags = regexp.MustCompile(`</?[a-zA-Z][^<>]*>`)

// plain is text the XML decoder read, as one line of plain text: HTML tags
// in it dropped, and the entities that escaped HTML leaves (&amp;,
// &#8211;) decoded, spaces collapsed.
func plain(s string) string {
	if strings.ContainsAny(s, "<&") {
		s = html.UnescapeString(tags.ReplaceAllString(s, " "))
	}
	return strings.Join(strings.Fields(s), " ")
}

// duration is an episode's length as the feed gives it, in seconds or
// h:mm:ss, as "1:02:05" or "58:10"; "" for anything else, or none.
func duration(s string) string {
	n := 0
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) > 3 {
		return ""
	}
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || (i > 0 && (len(p) != 2 || v > 59)) || v > 1e7 {
			return ""
		}
		n = n*60 + v
	}
	if n == 0 {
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
