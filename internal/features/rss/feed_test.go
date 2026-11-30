package rss

import (
	"errors"
	"testing"
	"time"
)

func TestParseRSS2(t *testing.T) {
	p, err := parse([]byte(`<?xml version="1.0" encoding="ISO-8859-1"?>
<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd" xmlns:atom="http://www.w3.org/2005/Atom">
<channel><title>Caf` + "\xe9" + ` &amp; Co</title><atom:link href="https://x.example/feed" rel="self"/><link>https://x.example/</link>
<item><title><![CDATA[Ep <b>1</b> &ndash; hi]]></title><guid isPermaLink="false">abc</guid>
<pubDate>Tue, 02 Jan 2024 00:00:00 GMT</pubDate><enclosure url="https://cdn.example/1.mp3" type="audio/mpeg"/>
<itunes:duration>58:10</itunes:duration></item>
<item><title>No id or link</title></item>
<item><description>nothing to know it by</description></item>
</channel></rss>`))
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
<updated>2026-11-30T01:02:03Z</updated></entry></feed>`))
	if err != nil || p.title != "Releases" || p.site != "https://x.example/releases" || len(p.items) != 1 ||
		p.items[0].link != "https://x.example/v1.2" || p.items[0].when.IsZero() {
		t.Errorf("Atom: %+v %v", p, err)
	}
	p, err = parse([]byte(`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/"
xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><title>Old</title><link>https://old.example/</link></channel>
<item><title>One</title><link>https://old.example/1</link><dc:date>2026-01-02</dc:date></item></rdf:RDF>`))
	if err != nil || p.title != "Old" || len(p.items) != 1 || p.items[0].link != "https://old.example/1" || p.items[0].when.IsZero() {
		t.Errorf("RSS 1.0: %+v %v", p, err)
	}
}

func TestParseNotAFeed(t *testing.T) {
	for _, body := range []string{"<html><body>hi</body></html>", "not xml at all", ""} {
		if _, err := parse([]byte(body)); !errors.Is(err, errNotFeed) {
			t.Errorf("parse(%q): %v", body, err)
		}
	}
}

func TestDuration(t *testing.T) {
	for in, want := range map[string]string{"3725": "1:02:05", "600": "10:00", "01:02:05": "1:02:05", "58:10": "58:10",
		"": "", "0": "", "soon": "", "1:2": ""} {
		if got := duration(in); got != want {
			t.Errorf("duration(%q) = %q, want %q", in, got, want)
		}
	}
}
