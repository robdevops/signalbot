package telegram

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/robdevops/signalbot/internal/bot"
	"github.com/robdevops/signalbot/internal/feature"
)

// Getting updates asks for button presses too.
func TestPollsPresses(t *testing.T) {
	f := newFake(t)
	c := connected(f.client())
	c.poll(context.Background(), 0)
	kinds, _ := f.callsTo("getUpdates")[0].Params["allowed_updates"].([]any)
	if !slices.Contains(kinds, any("callback_query")) {
		t.Fatalf("allowed_updates %v", kinds)
	}
}

// A press is the core's, with the message's ID and the button's data, and
// its Answer shows a toast.
func TestPressed(t *testing.T) {
	f := newFake(t)
	c := connected(f.client())
	press := func(from, chat string) (bot.Received, bool) {
		return c.event(parse(t, `{"update_id":1,"callback_query":{"id":"q1",`+from+`,"message":{"message_id":500,`+chat+`,"date":1},"data":"rain 7d"}}`))
	}
	r, ok := press(fromA, inDM)
	p, isPress := r.(bot.Pressed)
	if !ok || !isPress || p.Press.Chat != (feature.Chat{User: "1111111"}) || p.Press.Sent != 500 || p.Press.Data != "rain 7d" || p.Press.By.ID != "1111111" || p.Press.By.Name != "Alice Ames" {
		t.Fatalf("press %+v", r)
	}
	p.Answer("7 days " + strings.Repeat("x", 300))
	waitCalls(t, f, "answerCallbackQuery", 1)
	a := f.callsTo("answerCallbackQuery")[0].Params
	if a["callback_query_id"] != "q1" || !strings.HasPrefix(a["text"].(string), "7 days x") || len([]rune(a["text"].(string))) > maxToast {
		t.Fatalf("answer %v", a)
	}
	if r, ok := press(fromA, inGroup); !ok || r.(bot.Pressed).Press.Chat.GroupID != groupS {
		t.Fatalf("in a group %+v", r)
	}
	// With TELEGRAM_DM_USERS "all", anyone's press is the core's, Bob's in
	// his own DM too.
	if r, ok := press(`"from":{"id":2222222,"first_name":"Bob"}`, `"chat":{"id":2222222,"type":"private"}`); !ok || r.(bot.Pressed).Press.Chat.User != "2222222" {
		t.Fatalf("a stranger's press %+v", r)
	}
}

// Buttons go on the post's last message as an inline keyboard; a DM's
// keyboard as a persistent reply keyboard, or taken away; silent posts go
// without a notification. A group gets no reply keyboard.
func TestSendMarkup(t *testing.T) {
	f := newFake(t)
	f.results["sendPhoto"] = `{"message_id":601}`
	f.results["sendVoice"] = `{"message_id":701}`
	c := connected(f.client())
	buttons := feature.Markup{Silent: true, Buttons: [][]feature.Button{{{Label: "24h", Data: "rain 24h"}, {Label: "7d", Data: "rain 7d"}}}}
	inline := `{"inline_keyboard":[[{"callback_data":"rain 24h","text":"24h"},{"callback_data":"rain 7d","text":"7d"}]]}`
	asJSON := func(v any) string {
		if s, ok := v.(string); ok {
			return s
		}
		b, _ := json.Marshal(v)
		return string(b)
	}

	// Text past a message's limit: the buttons on the last part.
	c.Send(feature.Chat{GroupID: groupS}, strings.Repeat("word ", 1000), nil, nil, 0, nil, buttons)
	msgs := f.callsTo("sendMessage")
	if len(msgs) != 2 || msgs[0].Params["reply_markup"] != nil || asJSON(msgs[1].Params["reply_markup"]) != inline {
		t.Fatalf("parts %d, markup %v", len(msgs), msgs)
	}
	for _, m := range msgs {
		if m.Params["disable_notification"] != true {
			t.Fatalf("not silent: %v", m.Params)
		}
		if asJSON(m.Params["link_preview_options"]) != `{"is_disabled":true}` {
			t.Fatalf("a link preview: %v", m.Params)
		}
	}

	// A photo with its caption: the buttons on the photo.
	png := []byte("\x89PNG\r\n\x1a\n")
	c.Send(feature.Chat{User: "1111111"}, "Rain", []feature.Picture{{Data: png}}, nil, 0, nil, buttons)
	ph := f.callsTo("sendPhoto")
	if len(ph) != 1 || ph[0].Params["reply_markup"] != inline || ph[0].Params["disable_notification"] != "true" || len(f.callsTo("sendMessage")) != 2 {
		t.Fatalf("photo %+v", ph)
	}

	// An album, silent too.
	f.results["sendMediaGroup"] = `[{"message_id":602},{"message_id":603}]`
	c.Send(feature.Chat{User: "1111111"}, "Rain", []feature.Picture{{Data: png}, {Data: png}}, nil, 0, nil, feature.Markup{Silent: true})
	if mg := f.callsTo("sendMediaGroup"); len(mg) != 1 || mg[0].Params["disable_notification"] != "true" {
		t.Fatalf("album %+v", mg)
	}

	// A clip alone: the buttons on it.
	c.Send(feature.Chat{User: "1111111"}, "", nil, nil, 0, &feature.Clips{Audio: []byte("ID3")}, buttons)
	if v := f.callsTo("sendVoice"); len(v) != 1 || v[0].Params["reply_markup"] != inline || v[0].Params["disable_notification"] != "true" {
		t.Fatalf("voice %+v", v)
	}

	// A DM's keyboard, then none; a group gets neither.
	keys := feature.Markup{Keyboard: [][]feature.Key{{{Label: "🌧 Rain", Command: "/rain"}}}}
	c.Send(feature.Chat{User: "1111111"}, "Pick", nil, nil, 0, nil, keys)
	c.Send(feature.Chat{User: "1111111"}, "Bye", nil, nil, 0, nil, feature.Markup{NoKeyboard: true})
	c.Send(feature.Chat{GroupID: groupS}, "Pick", nil, nil, 0, nil, keys)
	msgs = f.callsTo("sendMessage")[2:]
	if got := asJSON(msgs[0].Params["reply_markup"]); got != `{"is_persistent":true,"keyboard":[[{"text":"🌧 Rain"}]],"resize_keyboard":true}` {
		t.Errorf("keyboard %s", got)
	}
	if got := asJSON(msgs[1].Params["reply_markup"]); got != `{"remove_keyboard":true}` {
		t.Errorf("no keyboard %s", got)
	}
	if msgs[2].Params["reply_markup"] != nil || msgs[0].Params["disable_notification"] != nil {
		t.Errorf("in a group %v", msgs[2].Params)
	}
}

// A delete names the bot's message; one already gone counts as deleted,
// and one Telegram refuses, such as one too old, doesn't.
func TestDelete(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := connected(f.client())
	dm := feature.Chat{User: "1111111"}
	if gone, _ := c.Delete(t.Context(), dm, 500); !gone {
		t.Error("not deleted")
	}
	if d := f.callsTo("deleteMessage"); len(d) != 1 || d[0].Params["message_id"] != float64(500) || d[0].Params["chat_id"] != "1111111" {
		t.Fatalf("deleteMessage %+v", d)
	}
	f.errs["deleteMessage"] = `{"ok":false,"error_code":400,"description":"Bad Request: message to delete not found"}`
	if gone, _ := c.Delete(t.Context(), dm, 500); !gone {
		t.Error("one already gone failed")
	}
	f.errs["deleteMessage"] = `{"ok":false,"error_code":400,"description":"Bad Request: message can't be deleted for everyone"}`
	if gone, why := c.Delete(t.Context(), dm, 500); gone || why != feature.Refused {
		t.Error("a refused delete passed")
	}
}

// An edit replaces a message's text, a photo's caption when it has no
// text, or its photo, with the buttons given, and with none only its
// buttons; "not modified" is done, and a refusal fails it.
func TestEdit(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := connected(f.client())
	dm := feature.Chat{User: "1111111"}
	buttons := feature.Markup{Buttons: [][]feature.Button{{{Label: "7d", Data: "rain 7d"}}}}
	inline := map[string]any{"inline_keyboard": []any{[]any{map[string]any{"text": "7d", "callback_data": "rain 7d"}}}}

	if got := c.Edit(dm, 500, "**Rain**, 7 days", nil, nil, nil, buttons); !reflect.DeepEqual(got, []int64{500}) {
		t.Fatalf("edit %v", got)
	}
	e := f.callsTo("editMessageText")
	if len(e) != 1 || e[0].Params["text"] != "Rain, 7 days" || e[0].Params["message_id"] != float64(500) || e[0].Params["chat_id"] != "1111111" ||
		!reflect.DeepEqual(e[0].Params["reply_markup"], inline) || e[0].Params["entities"] == nil || !reflect.DeepEqual(e[0].Params["link_preview_options"], map[string]any{"is_disabled": true}) {
		t.Fatalf("editMessageText %+v", e)
	}

	// A photo's message has no text: its caption, without buttons now.
	f.errs["editMessageText"] = `{"ok":false,"error_code":400,"description":"Bad Request: there is no text in the message to edit"}`
	if got := c.Edit(dm, 501, "Rain", nil, nil, nil, feature.Markup{}); !reflect.DeepEqual(got, []int64{501}) {
		t.Fatalf("caption edit %v", got)
	}
	if e := f.callsTo("editMessageCaption"); len(e) != 1 || e[0].Params["caption"] != "Rain" || e[0].Params["reply_markup"] != nil || e[0].Params["text"] != nil {
		t.Fatalf("editMessageCaption %+v", e)
	}

	// A new photo.
	png := []byte("\x89PNG\r\n\x1a\n")
	c.Edit(dm, 502, "Rain", []feature.Picture{{Data: png}}, nil, nil, buttons)
	m := f.callsTo("editMessageMedia")
	if len(m) != 1 || string(m[0].Files["photo"]) != string(png) || m[0].Params["message_id"] != "502" ||
		!strings.Contains(m[0].Params["media"].(string), `"caption":"Rain"`) || !strings.Contains(m[0].Params["reply_markup"].(string), "rain 7d") {
		t.Fatalf("editMessageMedia %+v", m)
	}

	// No text, no photo: only the buttons.
	c.Edit(dm, 503, "", nil, nil, nil, buttons)
	if r := f.callsTo("editMessageReplyMarkup"); len(r) != 1 || !reflect.DeepEqual(r[0].Params["reply_markup"], inline) {
		t.Fatalf("editMessageReplyMarkup %+v", r)
	}

	// Not modified is done; another refusal fails.
	f.errs["editMessageText"] = `{"ok":false,"error_code":400,"description":"Bad Request: message is not modified"}`
	if got := c.Edit(dm, 500, "same", nil, nil, nil, feature.Markup{}); !reflect.DeepEqual(got, []int64{500}) {
		t.Fatalf("not modified %v", got)
	}
	f.errs["editMessageText"] = `{"ok":false,"error_code":400,"description":"Bad Request: message to edit not found"}`
	if got := c.Edit(dm, 499, "gone", nil, nil, nil, feature.Markup{}); got != nil {
		t.Fatalf("a refused edit %v", got)
	}

	// A photo for a message Telegram won't put one on: a new message, with
	// the buttons.
	f.errs["editMessageMedia"] = `{"ok":false,"error_code":400,"description":"Bad Request: there is no media in the message to edit"}`
	f.results["sendPhoto"] = `{"message_id":601}`
	if got := c.Edit(dm, 504, "Rain", []feature.Picture{{Data: png}}, nil, nil, buttons); !reflect.DeepEqual(got, []int64{601}) {
		t.Fatalf("a photo sent anew %v", got)
	}
	if ph := f.callsTo("sendPhoto"); len(ph) != 1 || !strings.Contains(ph[0].Params["reply_markup"].(string), "rain 7d") || ph[0].Params["disable_notification"] != nil {
		t.Fatalf("sendPhoto %+v", ph)
	}
}

// A press's answer past Telegram's limit, in UTF-16 units, is cut to fit;
// one Telegram refuses is answered again without text, so the button stops
// spinning.
func TestAnswerPress(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := connected(f.client())
	c.answerPress("q1", strings.Repeat("🌧", 150))
	got := f.callsTo("answerCallbackQuery")[0].Params["text"].(string)
	if n := len(utf16.Encode([]rune(got))); n > maxToast || !strings.HasSuffix(got, "…") {
		t.Fatalf("%d units: %q", n, got)
	}
	if s := strings.Repeat("🌧", 100); toast(s) != s {
		t.Fatal("a toast that fits, cut")
	}
	f.errs["answerCallbackQuery"] = `{"ok":false,"error_code":400,"description":"Bad Request: MESSAGE_TOO_LONG"}`
	c.answerPress("q2", "Rain")
	a := f.callsTo("answerCallbackQuery")
	if len(a) != 3 || a[1].Params["text"] != "Rain" || a[2].Params["text"] != nil {
		t.Fatalf("answers %+v", a)
	}
}

// Telegram takes 100 buttons in a message, each in a row of its own if
// need be.
func TestButtonCaps(t *testing.T) {
	if caps := newFake(t).client().Caps(); caps.MaxButtons != 100 || caps.ButtonRows != 100 {
		t.Fatalf("caps %+v", caps)
	}
}

// A highlighted button is sent in Telegram's "primary" style, blue.
func TestHighlightedButton(t *testing.T) {
	kb := inlineKeyboard([][]feature.Button{{{Label: "On", Data: "a", Highlight: true}, {Label: "Off", Data: "b"},
		{Label: "Yes", Data: "c", Style: "success", Highlight: true}, {Label: "No", Data: "d", Style: "danger"}}})
	rows := kb["inline_keyboard"].([][]map[string]string)
	if rows[0][0]["style"] != "primary" || rows[0][1]["style"] != "" ||
		rows[0][2]["style"] != "success" || rows[0][3]["style"] != "danger" {
		t.Fatalf("%+v", rows)
	}
}

// An edit keeps a post's struck-through words struck through, as a
// strikethrough entity, and Telegram says it can edit and strike through.
func TestEditStrikethrough(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := connected(f.client())
	if caps := c.Caps(); !caps.Edit || caps.EditLimit != 0 || caps.EditWindow != 0 || !slices.Contains(caps.Styles, feature.StyleStrike) {
		t.Fatalf("caps %+v", caps)
	}
	if got := c.Edit(feature.Chat{User: "1111111"}, 500, "**Draft:** I like ~~tea~~ coffee", nil, nil, nil, feature.Markup{}); !reflect.DeepEqual(got, []int64{500}) {
		t.Fatalf("edit %v", got)
	}
	e := f.callsTo("editMessageText")
	if len(e) != 1 || e[0].Params["text"] != "Draft: I like tea coffee" {
		t.Fatalf("editMessageText %+v", e)
	}
	ents, _ := json.Marshal(e[0].Params["entities"])
	if !strings.Contains(string(ents), `{"length":3,"offset":14,"type":"strikethrough"}`) || !strings.Contains(string(ents), `"type":"bold"`) {
		t.Errorf("entities %s", ents)
	}
}

// A video already uploaded is put on a message, or sent, by its file ID,
// without its bytes; one whose ID Telegram refuses is uploaded again, and
// one it won't put on the message goes in a new one.
func TestEditVideo(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := connected(f.client())
	dm := feature.Chat{User: "1111111"}
	gate, pond := &feature.Video{Data: []byte("the gate")}, &feature.Video{Data: []byte("the pond")}
	mk := feature.Markup{Buttons: [][]feature.Button{{{Label: "Next", Data: "2"}}}}
	f.results["sendVideo"] = `{"message_id":500,"video":{"file_id":"gate-id"}}`
	f.results["editMessageMedia"] = `{"message_id":500,"animation":{"file_id":"pond-id"}}` // one without sound
	c.Send(dm, "Gate", nil, nil, 0, &feature.Clips{Video: gate}, mk)

	// edit puts v on message 500 and returns the last edit's media and file.
	edit := func(v *feature.Video, want int64) (map[string]any, string) {
		t.Helper()
		if got := c.Edit(dm, 500, "**Look**", nil, nil, &feature.Clips{Video: v}, mk); !reflect.DeepEqual(got, []int64{want}) {
			t.Fatalf("edit %v, want %d", got, want)
		}
		m := f.callsTo("editMessageMedia")
		last := m[len(m)-1]
		var media map[string]any
		json.Unmarshal([]byte(last.Params["media"].(string)), &media)
		if media["type"] != "video" || media["caption"] != "Look" || media["caption_entities"] == nil || media["supports_streaming"] != true ||
			last.Params["message_id"] != "500" || !strings.Contains(last.Params["reply_markup"].(string), `"callback_data":"2"`) {
			t.Fatalf("editMessageMedia %+v", last.Params)
		}
		return media, string(last.Files["video"])
	}
	if m, file := edit(pond, 500); m["media"] != "attach://video" || file != "the pond" {
		t.Fatalf("a new video: %v, %q", m, file)
	}
	for v, id := range map[*feature.Video]string{gate: "gate-id", pond: "pond-id"} {
		if m, file := edit(v, 500); m["media"] != id || file != "" {
			t.Fatalf("a known video: %v, %q", m, file)
		}
	}
	c.Send(dm, "Gate", nil, nil, 0, &feature.Clips{Video: gate}, mk)
	if s := f.callsTo("sendVideo"); len(s) != 2 || s[1].Params["video"] != "gate-id" || len(s[1].Files) != 0 {
		t.Fatalf("sent again: %+v", s)
	}

	// An ID refused: the bytes go, on the same message, and the new ID is kept.
	const bad = `{"ok":false,"error_code":400,"description":"Bad Request: wrong file identifier/HTTP URL specified"}`
	f.errs["editMessageMedia"] = bad // once
	f.results["editMessageMedia"] = `{"message_id":500,"video":{"file_id":"pond-id-2"}}`
	before := len(f.callsTo("editMessageMedia"))
	if m, file := edit(pond, 500); m["media"] != "attach://video" || file != "the pond" || len(f.callsTo("editMessageMedia")) != before+2 {
		t.Fatalf("a refused ID: %v, %q", m, file)
	}
	if m, _ := edit(pond, 500); m["media"] != "pond-id-2" {
		t.Fatalf("after it: %v", m)
	}
	f.errs["sendVideo"] = bad
	c.Send(dm, "Gate", nil, nil, 0, &feature.Clips{Video: gate}, mk)
	if s := f.callsTo("sendVideo"); len(s) != 4 || s[2].Params["video"] != "gate-id" || string(s[3].Files["video"]) != "the gate" || s[3].Params["video"] != nil {
		t.Fatalf("a send's refused ID: %+v", s)
	}

	// The message can't be edited: a new one, with the caption and buttons.
	f.errs["editMessageMedia"] = `{"ok":false,"error_code":400,"description":"Bad Request: message to edit not found"}`
	f.results["sendVideo"] = `{"message_id":601}`
	edit(&feature.Video{Data: []byte("the shed")}, 601)
	if s := f.callsTo("sendVideo"); len(s) != 5 || s[4].Params["caption"] != "Look" || s[4].Params["reply_markup"] == nil {
		t.Fatalf("sent anew: %+v", s)
	}
}

// A photo already uploaded, sent alone, in an album or put on a message,
// goes by the file ID of its largest size after; one whose ID Telegram
// refuses is uploaded again, whatever else is in its album.
func TestPhotoIDs(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := connected(f.client())
	dm := feature.Chat{User: "1111111"}
	gate, pond := feature.Picture{Data: []byte("the gate")}, feature.Picture{Data: []byte("the pond")}
	mk := feature.Markup{Buttons: [][]feature.Button{{{Label: "Next", Data: "2"}}}}
	send := func(pics ...feature.Picture) { c.Send(dm, "**Look**", pics, nil, 0, nil, feature.Markup{}) }
	last := func(method string, n int) (refs, bytes string) {
		t.Helper()
		calls := f.callsTo(method)
		if len(calls) != n {
			t.Fatalf("%d calls to %s, want %d", len(calls), method, n)
		}
		p := calls[n-1]
		if s, ok := p.Params["photo"].(string); ok {
			refs = s
		} else if js, ok := p.Params["media"].(string); ok {
			var one struct{ Media, Type string }
			var all []struct{ Media, Type string }
			if json.Unmarshal([]byte(js), &one) == nil {
				all = append(all, one)
			} else {
				json.Unmarshal([]byte(js), &all)
			}
			for _, m := range all {
				refs += m.Type + " " + m.Media + ";"
			}
		}
		for _, k := range []string{"p0", "p1", "photo"} {
			bytes += string(p.Files[k])
		}
		return refs, bytes
	}
	want := func(method string, n int, refs, bytes string) {
		t.Helper()
		if r, b := last(method, n); r != refs || b != bytes {
			t.Fatalf("%s: %q with %q, want %q with %q", method, r, b, refs, bytes)
		}
	}

	f.results["sendPhoto"] = `{"message_id":500,"photo":[{"file_id":"small"},{"file_id":"gate-id"}]}`
	send(gate)
	want("sendPhoto", 1, "attach://p0", "the gate")
	send(gate)
	want("sendPhoto", 2, "gate-id", "")
	f.results["sendMediaGroup"] = `[{"message_id":501,"photo":[{"file_id":"gate-id"}]},{"message_id":502,"photo":[{"file_id":"pond-id"}]}]`
	send(gate, pond)
	want("sendMediaGroup", 1, "photo gate-id;photo attach://p1;", "the pond")
	send(gate, pond)
	want("sendMediaGroup", 2, "photo gate-id;photo pond-id;", "")
	c.Edit(dm, 500, "Pond", []feature.Picture{pond}, nil, nil, mk)
	want("editMessageMedia", 1, "photo pond-id;", "")

	const bad = `{"ok":false,"error_code":400,"description":"Bad Request: wrong file identifier/HTTP URL specified"}`
	f.errs["editMessageMedia"] = bad
	f.results["editMessageMedia"] = `{"message_id":500,"photo":[{"file_id":"pond-id-2"}]}`
	if got := c.Edit(dm, 500, "Pond", []feature.Picture{pond}, nil, nil, mk); !reflect.DeepEqual(got, []int64{500}) {
		t.Fatalf("edit %v", got)
	}
	want("editMessageMedia", 3, "photo attach://photo;", "the pond")
	f.errs["sendPhoto"] = bad
	send(pond)
	want("sendPhoto", 4, "attach://p0", "the pond")
	f.errs["sendMediaGroup"] = bad
	send(gate, pond)
	want("sendMediaGroup", 4, "photo attach://p0;photo attach://p1;", "the gatethe pond")
}

// A clip Telegram refuses leaves the buttons to a message of their own,
// where the text went as the caption of what came before it.
func TestButtonsOutliveRefusedClip(t *testing.T) {
	mk := feature.Markup{Buttons: [][]feature.Button{{{Label: "Next", Data: "next"}}}}
	for name, text := range map[string]string{"a caption": "Look", "no text": ""} {
		for _, video := range []*feature.Video{nil, {Data: []byte("an mp4")}} {
			captureLogs(t)
			f := newFake(t)
			f.results["sendPhoto"], f.results["sendVideo"] = `{"message_id":601}`, `{"message_id":601}`
			f.errs["sendVoice"] = `{"ok":false,"error_code":400,"description":"Bad Request: wrong file"}`
			var pics []feature.Picture
			if video == nil {
				pics = []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\n")}}
			}
			ids := connected(f.client()).Send(feature.Chat{GroupID: groupS}, text, pics, nil, 0, &feature.Clips{Audio: []byte("ID3 clip"), Video: video}, mk)
			m := f.callsTo("sendMessage")
			if !reflect.DeepEqual(ids, []int64{601, 500}) || len(m) != 1 || m[0].Params["text"] != "·" || m[0].Params["reply_markup"] == nil {
				t.Errorf("%s, video %v: ids %v, sendMessage %+v", name, video != nil, ids, m)
			}
		}
	}
}

// A silent post whose edit goes as a new message is silent there too.
func TestEditAnewSilent(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	c := connected(f.client())
	ch, mk := feature.Chat{GroupID: groupS}, feature.Markup{Silent: true}
	no := `{"ok":false,"error_code":400,"description":"Bad Request: there is no media in the message to edit"}`
	f.errs["editMessageMedia"] = no
	c.Edit(ch, 504, "Rain", []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\n")}}, nil, nil, mk)
	f.errs["editMessageMedia"] = no
	c.Edit(ch, 504, "Rain", nil, nil, &feature.Clips{Video: &feature.Video{Data: []byte("an mp4")}}, mk)
	for _, method := range []string{"sendPhoto", "sendVideo"} {
		if s := f.callsTo(method); len(s) != 1 || s[0].Params["disable_notification"] != "true" {
			t.Errorf("%s %+v", method, s)
		}
	}
}

// A picture Telegram refuses after a video, with no text, leaves the
// buttons to a message of their own.
func TestButtonsOutliveRefusedPicture(t *testing.T) {
	captureLogs(t)
	f := newFake(t)
	f.results["sendVideo"] = `{"message_id":601}`
	f.errs["sendPhoto"] = `{"ok":false,"error_code":400,"description":"Bad Request: wrong file"}`
	mk := feature.Markup{Buttons: [][]feature.Button{{{Label: "Next", Data: "next"}}}}
	ids := connected(f.client()).Send(feature.Chat{GroupID: groupS}, "", []feature.Picture{{Data: []byte("\x89PNG\r\n\x1a\n")}}, nil, 0, &feature.Clips{Video: &feature.Video{Data: []byte("an mp4")}}, mk)
	m := f.callsTo("sendMessage")
	if !reflect.DeepEqual(ids, []int64{601, 500}) || len(m) != 1 || m[0].Params["text"] != "·" || m[0].Params["reply_markup"] == nil {
		t.Errorf("ids %v, sendMessage %+v", ids, m)
	}
}
