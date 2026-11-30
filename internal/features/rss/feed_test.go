package rss

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseRSS2(t *testing.T) {
	p, err := parse([]byte(`<?xml version="1.0" encoding="ISO-8859-1"?>
<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:atom="http://www.w3.org/2005/Atom">
<channel><title>Caf`+"\xe9"+` &amp; Co</title><atom:link href="https://x.example/feed" rel="self"/><link>https://x.example/</link>
<item><title><![CDATA[Ep <b>1</b> &ndash; hi]]></title><guid isPermaLink="false">abc</guid>
<pubDate>Tue, 02 Jan 2024 00:00:00 GMT</pubDate><enclosure url="https://cdn.example/1.mp3" type="audio/mpeg"/>
<itunes:duration>58:10</itunes:duration></item>
<item><title>No id or link</title></item>
<item><description>nothing to know it by</description></item>
</channel></rss>`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if p.title != "Café & Co" || p.site != "https://x.example/" || len(p.items) != 2 {
		t.Fatalf("parsed %+v", p)
	}
	it := p.items[0]
	if it.title != "Ep 1 – hi" || it.link != "https://cdn.example/1.mp3" || it.duration != "58:10" ||
		!it.when.Equal(time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)) || it.id == "" {
		t.Errorf("item %+v", it)
	}
	if p.items[1].title != "No id or link" || p.items[1].id == it.id {
		t.Errorf("an item known by its title: %+v", p.items[1])
	}
}

func TestParseAtomAndRDF(t *testing.T) {
	p, err := parse([]byte(`<feed xmlns="http://www.w3.org/2005/Atom"><title type="html">Releases</title>
<link rel="self" href="https://x.example/atom"/><link href="https://x.example/releases"/>
<entry><id>tag:x,1</id><title>v1.2</title><link rel="alternate" href="https://x.example/v1.2"/>
<updated>2026-11-30T01:02:03Z</updated></entry></feed>`), nil)
	if err != nil || p.title != "Releases" || p.site != "https://x.example/releases" || len(p.items) != 1 ||
		p.items[0].link != "https://x.example/v1.2" || p.items[0].when.IsZero() {
		t.Errorf("Atom: %+v %v", p, err)
	}
	p, err = parse([]byte(`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/"
xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><title>Old</title><link>https://old.example/</link></channel>
<item><title>One</title><link>https://old.example/1</link><dc:date>2026-01-02</dc:date></item></rdf:RDF>`), nil)
	if err != nil || p.title != "Old" || len(p.items) != 1 || p.items[0].link != "https://old.example/1" || p.items[0].when.IsZero() {
		t.Errorf("RSS 1.0: %+v %v", p, err)
	}
}

func TestParseNotAFeed(t *testing.T) {
	for _, body := range []string{"<html><body>hi</body></html>", "not xml at all", ""} {
		if _, err := parse([]byte(body), nil); !errors.Is(err, errNotFeed) {
			t.Errorf("parse(%q): %v", body, err)
		}
	}
}

func TestDuration(t *testing.T) {
	for in, want := range map[string]string{"3725": "1:02:05", "600": "10:00", "01:02:05": "1:02:05", "58:10": "58:10",
		"00:58:10": "58:10", "0:00": "", "": "", "0": "", "soon": "", "1:2": "", "1:2:3:4": ""} {
		if got := duration(in); got != want {
			t.Errorf("duration(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseOwnTitlesAndLinks(t *testing.T) {
	base, _ := url.Parse("https://blog.example/feeds/all.xml")
	p, err := parse([]byte(`<rss xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:atom="http://www.w3.org/2005/Atom">
<channel><title>Show</title><atom:link href="https://blog.example/self" rel="self"/><link>/</link>
<item><title>The real title</title><itunes:title>Short</itunes:title><guid>https://blog.example/p/1</guid></item>
<item><title>Relative</title><link>../p/2</link></item>
<item><title>Not a page</title><guid>abc-3</guid><enclosure url="https://cdn.example/3.mp3"/></item>
</channel></rss>`), base)
	if err != nil || p.site != "https://blog.example/" || len(p.items) != 3 {
		t.Fatalf("parsed %+v %v", p, err)
	}
	for i, want := range [][2]string{{"The real title", "https://blog.example/p/1"}, {"Relative", "https://blog.example/p/2"},
		{"Not a page", "https://cdn.example/3.mp3"}} {
		if it := p.items[i]; it.title != want[0] || it.link != want[1] {
			t.Errorf("item %d: %q %q, want %q %q", i, it.title, it.link, want[0], want[1])
		}
	}
	p, _ = parse([]byte(`<feed xmlns="http://www.w3.org/2005/Atom"><title type="xhtml"><div xmlns="http://www.w3.org/1999/xhtml">A &amp; <b>B</b></div></title></feed>`), nil)
	if p.title != "A & B" {
		t.Errorf("an XHTML title: %q", p.title)
	}
}

func TestParseKeepsTheNewest(t *testing.T) {
	var b strings.Builder
	b.WriteString("<rss><channel><title>Many</title>")
	for i := range maxListed + 50 { // oldest first, as a few feeds list them
		fmt.Fprintf(&b, "<item><title>%d</title><guid>g%d</guid><pubDate>%s</pubDate></item>", i, i,
			time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i)*time.Hour).Format(time.RFC1123Z))
	}
	b.WriteString("</channel></rss>")
	p, err := parse([]byte(b.String()), nil)
	if err != nil || len(p.items) != maxListed || p.items[0].title != fmt.Sprint(maxListed+49) {
		t.Errorf("%d items, the first %q; %v", len(p.items), p.items[0].title, err)
	}
}
