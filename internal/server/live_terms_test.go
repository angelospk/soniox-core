package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/angelospk/soniox-core/internal/soniox"
)

func TestLiveContextTerms(t *testing.T) {
	dir := t.TempDir()
	writePref(t, dir, "vocabulary.txt", "  # comment\r\n  OpenCouncil  \r\n\n opencouncil\nAcme, Inc.\n")
	opts := make(chan soniox.Options, 1)
	s := &Server{PrefsDir: dir, KeyResolver: func(context.Context) (string, error) { return "test", nil },
		stream: func(_ context.Context, opt soniox.Options, _ <-chan []byte, cb soniox.Callbacks) (string, error) {
			opts <- opt
			cb.OnFinal("hello", nil)
			if cb.OnFinalTokens != nil {
				cb.OnFinalTokens([]soniox.TimedToken{{Text: "hello", Speaker: "A"}})
			}
			return "hello", nil
		}}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	for _, tc := range []struct {
		name, query string
		want        []string
		diarize     bool
		rate        int
	}{
		{"automatic", "", []string{"OpenCouncil", "Acme, Inc."}, false, 24000},
		{"merge", "terms=a,b&terms=c&terms=OPENCOUNCIL,,+B+", []string{"OpenCouncil", "Acme, Inc.", "a", "b", "c"}, false, 24000},
		{"explicit only", "vocab=0&terms=Foo,foo", []string{"Foo"}, false, 24000},
		{"disabled", "vocab=FaLsE", nil, false, 24000},
		{"speakers", "diarization=1&rate=16000&vocab=0&terms=Council", []string{"Council"}, true, 16000},
		{"empty rate", "rate=&vocab=0", nil, false, 24000},
		{"explicit rate", "rate=24000&vocab=0", nil, false, 24000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/live?autoclean=0&"+tc.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			var final map[string]any
			if err := conn.ReadJSON(&final); err != nil {
				t.Fatal(err)
			}
			if len(final) != 2 || final["type"] != "final" || final["text"] != "hello" {
				t.Fatalf("final = %v", final)
			}
			opt := <-opts
			if opt.SampleRate != tc.rate {
				t.Errorf("rate = %d, want %d", opt.SampleRate, tc.rate)
			}
			if !slices.Equal(opt.ContextTerms, tc.want) || opt.Diarization != tc.diarize {
				t.Errorf("terms = %q, diarization = %v", opt.ContextTerms, opt.Diarization)
			}
			if tc.diarize {
				var msg struct {
					Type   string
					Tokens []soniox.TimedToken
				}
				if err := conn.ReadJSON(&msg); err != nil {
					t.Fatal(err)
				}
				if msg.Type != "final_tokens" || len(msg.Tokens) != 1 || msg.Tokens[0].Speaker != "A" {
					t.Fatalf("speaker event = %+v", msg)
				}
			}
			var done struct{ Type string }
			if err := conn.ReadJSON(&done); err != nil || done.Type != "done" {
				t.Fatalf("done = %+v, err = %v", done, err)
			}
		})
	}
}

func TestLiveContextTermLimit(t *testing.T) {
	var vocab strings.Builder
	for i := range 501 {
		fmt.Fprintf(&vocab, "w%d\nW%d\n", i, i)
	}
	s := Server{PrefsDir: t.TempDir(), Vocab: vocab.String()}
	got := s.liveContextTerms(map[string][]string{"terms": {"extra"}})
	if len(got) != 500 || got[499] != "w499" {
		t.Fatalf("expected first 500 unique terms, got %d", len(got))
	}
}

func TestLiveContextTermBudgetAndGreek(t *testing.T) {
	t.Run("oversized line skipped without dropping later terms", func(t *testing.T) {
		huge := strings.Repeat("α", 4500)
		s := Server{PrefsDir: t.TempDir(), Vocab: "\uFEFF# bom comment\n" + huge + "\nΣωκράτης\nΣΩΚΡΆΤΗΣ\nFoni\n"}
		got := s.liveContextTerms(nil)
		want := []string{"Σωκράτης", "Foni"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("500 long Greek terms capped within rune budget", func(t *testing.T) {
		var vocab strings.Builder
		for i := range 500 {
			fmt.Fprintf(&vocab, "ΔημοτικόΣυμβούλιο_%03d_%s\n", i, strings.Repeat("ω", 25))
		}
		s := Server{PrefsDir: t.TempDir(), Vocab: vocab.String()}
		got := s.liveContextTerms(nil)
		if len(got) == 0 || len(got) >= 500 {
			t.Fatalf("expected budget cap below 500, got %d terms", len(got))
		}
		totalRunes := 0
		for i, term := range got {
			totalRunes += utf8.RuneCountInString(term)
			if i > 0 {
				totalRunes += 2
			}
		}
		if totalRunes > 4000 {
			t.Fatalf("total runes %d exceeded 4000 budget", totalRunes)
		}
	})
}

func TestLiveRejectsInvalidRateBeforeUpgrade(t *testing.T) {
	for _, rate := range []string{"8000", "abc"} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/live?rate="+rate, nil)
		(&Server{}).handleLive(w, r)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "rate must be 16000 or 24000") {
			t.Errorf("rate=%s: got %d %q", rate, w.Code, w.Body.String())
		}
	}
}
