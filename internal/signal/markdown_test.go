package signal

import (
	"fmt"
	"github.com/robdevops/signalbot/internal/kit/mdstyle"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/robdevops/signalbot/internal/feature"
)

func TestMarkdown(t *testing.T) {
	for _, tc := range []struct {
		md, text string
		styles   []string
	}{
		{"plain words", "plain words", nil},
		{"a **bold** word", "a bold word", []string{"2:4:BOLD"}},
		{"a __bold__ word", "a bold word", []string{"2:4:BOLD"}},
		{"an *italic* and _italic_", "an italic and italic", []string{"3:6:ITALIC", "14:6:ITALIC"}},
		{"~~gone~~ and ||secret||", "gone and secret", []string{"0:4:STRIKETHROUGH", "9:6:SPOILER"}},
		{"run `go test` now", "run go test now", []string{"4:7:MONOSPACE"}},
		{"***both***", "both", []string{"0:4:BOLD", "0:4:ITALIC"}},
		{"*an **inner** one*", "an inner one", []string{"3:5:BOLD", "0:12:ITALIC"}},
		{"**bold with `code`**", "bold with code", []string{"0:14:BOLD", "10:4:MONOSPACE"}},
		// Word boundaries and unmatched markers.
		{"2*3*4", "2*3*4", nil},
		{"snake_case_name", "snake_case_name", nil},
		{"a * b * c", "a * b * c", nil},
		{"**not closed", "**not closed", nil},
		{"one `tick", "one `tick", nil},
		{"****", "****", nil},
		{"**bold**text", "**bold**text", nil},
		{"слово**ещё**слово", "слово**ещё**слово", nil},
		// Han, kana and Hangul have no word boundary to keep to.
		{"我_真的_不知道", "我真的不知道", []string{"1:2:ITALIC"}},
		{"コーヒー**とても**ー、好き", "コーヒーとてもー、好き", []string{"4:3:BOLD"}},
		{"나는**정말**로", "나는정말로", []string{"2:2:BOLD"}},
		// But a file name keeps its "_", wherever it starts and whatever follows.
		{"報告_2024_最終.xlsx", "報告_2024_最終.xlsx", nil},
		{"請看報告_2024_最終.xlsx。", "請看報告_2024_最終.xlsx。", nil},
		{"報告_初稿_最終.docx, 資料_二_三.mp3.", "報告_初稿_最終.docx, 資料_二_三.mp3.", nil},
		{"レポート__最終__版.tar.gz（新）と보고서_최종_본.hwp", "レポート__最終__版.tar.gz（新）と보고서_최종_본.hwp", nil},
		{"_報告_.xlsx", "_報告_.xlsx", nil},
		{"[報告_最終_版.pdf](https://x.org)", "報告_最終_版.pdf (https://x.org)", nil},
		{"**報告_2024_最終.xlsx**很_重要_", "報告_2024_最終.xlsx很重要", []string{"0:15:BOLD", "16:2:ITALIC"}},
		{"*報告_2024_最終.xlsx* _報告_2024_最終.xlsx_", "報告_2024_最終.xlsx 報告_2024_最終.xlsx", []string{"0:15:ITALIC", "16:15:ITALIC"}},
		{"我_真的_不知道，見報告_二_版.txt", "我真的不知道，見報告_二_版.txt", []string{"1:2:ITALIC"}},
		{"我_真的_不知道https://x.org/a.png", "我真的不知道https://x.org/a.png", []string{"1:2:ITALIC"}},
		{"我_真的_付了3.50", "我真的付了3.50", []string{"1:2:ITALIC"}},
		{"看報告_二_版.txt和`a.b`，我_真的_看", "看報告_二_版.txt和a.b，我真的看", []string{"17:2:ITALIC", "12:3:MONOSPACE"}},
		{"_notes_.txt a_b_.txt", "notes.txt a_b_.txt", []string{"0:5:ITALIC"}},
		// Nothing in code is converted.
		{"`**raw** _x_`", "**raw** _x_", []string{"0:11:MONOSPACE"}},
		{"*a `b*` c*", "a b* c", []string{"0:6:ITALIC", "2:2:MONOSPACE"}},
		{"```go\nx := **y**\n_z_\n```\nafter", "x := **y**\n_z_\nafter", []string{"0:14:MONOSPACE"}},
		{"```\nnot closed", "```\nnot closed", nil},
		// Headings, links, and what stays as written.
		{"# Title\nbody", "Title\nbody", []string{"0:5:BOLD"}},
		{"### A *b*", "A b", []string{"0:3:BOLD", "2:1:ITALIC"}},
		{"####### seven", "####### seven", nil},
		{"#hashtag", "#hashtag", nil},
		{"see [the docs](https://x.org/a_b_c).", "see the docs (https://x.org/a_b_c).", nil},
		{"[https://x.org](https://x.org)", "https://x.org", nil},
		{"[**b**](https://x.org)", "b (https://x.org)", []string{"0:1:BOLD"}},
		{"[a](no url)", "[a](no url)", nil},
		{"- one\n* two\n> quote\n| a | b |", "- one\n* two\n> quote\n| a | b |", nil},
		// A bare URL is copied as it is, and ends where the text around it goes on.
		{"见 https://x.org/中_文_字 。", "见 https://x.org/中_文_字 。", nil},
		{"https://x.org/中__文__字_", "https://x.org/中__文__字_", nil},
		{"HTTP://x.org/*/a/*, https://x.org/(中_文_)字_名_一.", "HTTP://x.org/*/a/*, https://x.org/(中_文_)字_名_一.", nil},
		{"*https://x.org/a*", "https://x.org/a", []string{"0:15:ITALIC"}},
		{"_https://x.org/中_文_字_.", "https://x.org/中_文_字.", []string{"0:19:ITALIC"}},
		{"_https://x.org/a._ b", "https://x.org/a. b", []string{"0:16:ITALIC"}},
		{"**see https://x.org**, or ***https://y.org***", "see https://x.org, or https://y.org", []string{"0:17:BOLD", "22:13:BOLD", "22:13:ITALIC"}},
		{"*see https://x.org/*/a.*.png now*", "see https://x.org/*/a.*.png now", []string{"0:31:ITALIC"}},
		{"**https://x.org/a**です", "https://x.org/aです", []string{"0:15:BOLD"}},
		{"见https://x.org/a，**重要**，https://x.org/a和**重要**", "见https://x.org/a，重要，https://x.org/a和重要", []string{"17:2:BOLD", "36:2:BOLD"}},
		{"(https://x.org/a)_真_ |https://x.org/a|**b**|", "(https://x.org/a)真 |https://x.org/a|b|", []string{"36:1:BOLD", "17:1:ITALIC"}},
		{"||https://x.org/中_文_字|| ~~https://x.org~~", "https://x.org/中_文_字 https://x.org", []string{"20:13:STRIKETHROUGH", "0:19:SPOILER"}},
		{"_see [中](https://x.org/中_文_字)_吧", "see 中 (https://x.org/中_文_字)吧", []string{"0:27:ITALIC"}},
		{"_https://x.org/a_—see https://x.org/b…_真_", "https://x.org/a—see https://x.org/b…真", []string{"0:15:ITALIC", "36:1:ITALIC"}},
		{"**[https://x.org](https://x.org)**", "https://x.org", []string{"0:13:BOLD"}},
		// UTF-16 offsets.
		{"\U0001F389 **yay** \U0001F389", "\U0001F389 yay \U0001F389", []string{"3:3:BOLD"}},
		{"**\U0001F389**", "\U0001F389", []string{"0:2:BOLD"}},
	} {
		s := mdstyle.Parse(tc.md, false)
		if got := string(s.Runes); got != tc.text {
			t.Errorf("%q: text %q, want %q", tc.md, got, tc.text)
		}
		if got := textStyles(s); !reflect.DeepEqual(got, tc.styles) {
			t.Errorf("%q: styles %v, want %v", tc.md, got, tc.styles)
		}
	}
}

// Styles survive the own-@name stripping and the trimming, and a long
// reply stays one message with its styles whole.
func TestPrepareKeepsStyles(t *testing.T) {
	m, ok := prepare("@Bot **hi** @Alice", "Bot", false)
	if !ok || string(m.Runes) != "hi @Alice" {
		t.Fatalf("got %q", string(m.Runes))
	}
	if got := textStyles(m); !reflect.DeepEqual(got, []string{"0:2:BOLD"}) {
		t.Errorf("styles %v", got)
	}
	long := "**" + strings.Repeat("a ", 1500) + "\U0001F389 past the old limit** after"
	m, _ = prepare(long, "Bot", false)
	if n := len(m.Runes); !strings.HasSuffix(string(m.Runes), "limit after") || !reflect.DeepEqual(textStyles(m), []string{"0:" + strconv.Itoa(n-len(" after")+1) + ":BOLD"}) { // the emoji is two units
		t.Errorf("long: %d runes, styles %v", n, textStyles(m))
	}
}

// Send passes the styles, and mentions land on the converted text.
func TestSendStyles(t *testing.T) {
	f := newFake(t)
	c := newClient(f.sock, only(), nil)
	run(t, c, f)
	c.Send(feature.Chat{User: aliceID}, "**\U0001F389 big** news, @Alice: see `x`", nil, map[string]string{"alice": "u-a"}, 0, nil, feature.Markup{})
	eventually(t, "a send", func() bool { return len(f.calls("send")) == 1 })
	s := f.calls("send")[0]
	if s["message"] != "\U0001F389 big news, @Alice: see x" {
		t.Errorf("message %q", s["message"])
	}
	if got := fmt.Sprint(s["textStyle"]); got != "[0:6:BOLD 25:1:MONOSPACE]" {
		t.Errorf("styles %v", got)
	}
	if got := fmt.Sprint(s["mention"]); got != "[13:6:u-a]" {
		t.Errorf("mentions %v", got)
	}
	c.Send(feature.Chat{User: aliceID}, "plain", nil, nil, 0, nil, feature.Markup{})
	eventually(t, "a second send", func() bool { return len(f.calls("send")) == 2 })
	if _, ok := f.calls("send")[1]["textStyle"]; ok {
		t.Errorf("styles on plain text")
	}
}
