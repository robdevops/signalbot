package discord

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robdevops/signalbot/internal/feature"
)

// failing has f do as how says of each request: "drop" its connection,
// tell it to "wait" long, answer "500", or "" as usual.
func failing(f *fake, how func(r *http.Request) string) {
	inner := f.srv.Config.Handler
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch how(r) {
		case "drop":
			panic(http.ErrAbortHandler)
		case "wait":
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"message":"You are being rate limited.","retry_after":9999}`))
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"message":"500: Internal Server Error","code":0}`))
		default:
			inner.ServeHTTP(w, r)
		}
	})
}

// Files whose upload fails while Discord answers, even by using up their
// time, are left off, and the text, embeds, buttons and later messages go.
func TestSendFilesFail(t *testing.T) {
	defer func(d time.Duration) { messageTimeout = d }(messageTimeout)
	messageTimeout = 100 * time.Millisecond
	captureLogs(t)
	pics := []feature.Picture{{Data: []byte("p1")}}
	mk := feature.Markup{Buttons: [][]feature.Button{{{Label: "Next", Data: "next"}}}}
	route := "POST /channels/" + chanID + "/messages"
	for _, tc := range []struct {
		how, text string
		msgs      int
	}{
		{"drop", "The gate.", 1},
		{"500", "The gate.", 1},
		{"slow", "The gate.", 1},
		{"drop", "", 1}, // the buttons alone
		{"drop", strings.Repeat("The lantern swings.\n\n", 400), 2},
	} {
		f := newFake(t)
		failing(f, func(r *http.Request) string {
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
				return ""
			}
			if tc.how == "slow" {
				io.Copy(io.Discard, r.Body) // or its end isn't noticed
				<-r.Context().Done()
				return "drop"
			}
			return tc.how
		})
		c := connected(f.client())
		var why feature.Failure
		sent := c.Send(feature.Chat{GroupID: group}, tc.text, pics, nil, 0, &feature.Clips{Why: &why}, mk)
		calls := f.callsTo(route)
		if len(sent) < tc.msgs || len(sent) != len(calls) || calls[len(calls)-1].Body["components"] == nil || why != feature.Refused {
			t.Errorf("%s: sent %v, why %v, %d calls", tc.how, sent, why, len(calls))
		}
		if tc.msgs == 1 && calls[0].Body["content"] != tc.text {
			t.Errorf("%s: %+v", tc.how, calls[0].Body)
		}
	}
}

// A post told to wait as its files go up, or whose DM can't be opened, waits.
func TestSendWaits(t *testing.T) {
	captureLogs(t)
	for _, tc := range []struct {
		how  string
		chat feature.Chat
		why  feature.Failure
	}{
		{"wait", feature.Chat{GroupID: group}, feature.Down},
		{"wait", feature.Chat{User: prefix + alice}, feature.Down},
		{"drop", feature.Chat{User: prefix + alice}, feature.Unsure},
	} {
		f := newFake(t)
		failing(f, func(r *http.Request) string {
			if r.Method == http.MethodPost {
				return tc.how
			}
			return ""
		})
		c := connected(f.client())
		var why feature.Failure
		if sent := c.Send(tc.chat, "The gate.", []feature.Picture{{Data: []byte("p1")}}, nil, 0, &feature.Clips{Why: &why}, feature.Markup{}); len(sent) != 0 || why != tc.why {
			t.Errorf("%+v: sent %v, why %v", tc, sent, why)
		}
	}
}

// A failed edit says why: by its own error, though Discord answers at once
// after it.
func TestEditFailure(t *testing.T) {
	captureLogs(t)
	var got []feature.Failure
	for _, how := range []string{"drop", "500", "wait", "gone", "drop all"} {
		f := newFake(t)
		failing(f, func(r *http.Request) string {
			if how == "drop all" {
				return "drop"
			}
			if r.Method == http.MethodPatch {
				return how
			}
			return ""
		})
		if how == "gone" {
			f.errs["PATCH /channels/"+chanID+"/messages/5"] = []int{404}
		}
		c := connected(f.client())
		var why feature.Failure
		if ids := c.Edit(feature.Chat{GroupID: group}, 5, "Hi, Bob.", nil, nil, &feature.Clips{Why: &why}, feature.Markup{}); len(ids) != 0 {
			t.Errorf("%s: %v", how, ids)
		}
		got = append(got, why)
	}
	if want := []feature.Failure{feature.Unsure, feature.Unsure, feature.Down, feature.Refused, feature.Down}; !slices.Equal(got, want) {
		t.Fatalf("why %v, want %v", got, want)
	}
}

// A 429 says how long to wait in its JSON, or, from the front end, in its
// Retry-After header; one that doesn't say waits a second.
func TestRateLimitWait(t *testing.T) {
	for _, tc := range []struct {
		body, header string
		want         time.Duration
	}{
		{`{"retry_after":0.25}`, "7", 250 * time.Millisecond},
		{"<html>", "7", 7 * time.Second},
		{"<html>", "", time.Second},
		{"<html>", "Wed, 21 Oct 2015 07:28:00 GMT", time.Second},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.header != "" {
				w.Header().Set("Retry-After", tc.header)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(tc.body))
		}))
		f := newFake(t)
		c := f.client()
		c.base = srv.URL
		if got, err := c.attempt(t.Context(), http.MethodGet, "/x", "", nil, nil); got != tc.want || kind(err) != feature.Down {
			t.Errorf("%s, Retry-After %q: wait %v, %v", tc.body, tc.header, got, err)
		}
		srv.Close()
	}
}
