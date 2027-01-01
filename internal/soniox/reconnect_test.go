package soniox

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	sdk "github.com/moxierobots/soniox-stt-go"
)

// fakeClient stands in for the SDK client. failOn[n] makes the n-th send
// (counted across all sessions, from 1) fail.
type fakeClient struct {
	opts sdk.ClientOptions
	rec  *fakeRec
}

type fakeRec struct {
	mu       sync.Mutex
	sessions int
	sends    int
	failOn   map[int]bool
	got      [][]byte // chunks accepted, in order
	failAll  bool
	starts   []sdk.SessionOptions
	results  []sdk.Response
}

func (f *fakeClient) Start(_ context.Context, opt sdk.SessionOptions) error {
	f.rec.starts = append(f.rec.starts, opt)
	return nil
}
func (f *fakeClient) SendAudio(b []byte) error {
	f.rec.mu.Lock()
	defer f.rec.mu.Unlock()
	f.rec.sends++
	if f.rec.failAll || f.rec.failOn[f.rec.sends] {
		return errors.New("write deadline exceeded")
	}
	if i := len(f.rec.got); i < len(f.rec.results) {
		f.opts.OnResult(&f.rec.results[i])
	}
	f.rec.got = append(f.rec.got, append([]byte(nil), b...))
	return nil
}
func (f *fakeClient) Stop() error  { go f.opts.OnFinished(); return nil }
func (f *fakeClient) Cancel()      {}
func (f *fakeClient) Close() error { return nil }

func useFake(t *testing.T, rec *fakeRec) {
	t.Helper()
	oldNew, oldBackoff := newClient, backoff
	newClient = func(o sdk.ClientOptions) sttClient {
		rec.mu.Lock()
		rec.sessions++
		rec.mu.Unlock()
		return &fakeClient{opts: o, rec: rec}
	}
	backoff = func(int) time.Duration { return 0 }
	t.Cleanup(func() { newClient, backoff = oldNew, oldBackoff })
}

// A send error mid-dictation reconnects, resends the failed chunk, and drains
// the rest of the audio in the new session.
func TestStreamReconnectsOnSendError(t *testing.T) {
	rec := &fakeRec{failOn: map[int]bool{2: true}}
	useFake(t, rec)
	audio := make(chan []byte, 3)
	audio <- []byte("a")
	audio <- []byte("b")
	audio <- []byte("c")
	close(audio)
	var reconnects int
	_, err := Stream(context.Background(), Options{}, audio,
		Callbacks{OnReconnect: func(int) { reconnects++ }})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if rec.sessions != 2 || reconnects != 1 {
		t.Fatalf("sessions=%d reconnects=%d", rec.sessions, reconnects)
	}
	want := []string{"a", "b", "c"}
	if len(rec.got) != len(want) {
		t.Fatalf("got %q, want %q", rec.got, want)
	}
	for i := range want {
		if string(rec.got[i]) != want[i] {
			t.Fatalf("got %q, want %q", rec.got, want)
		}
	}
}

// When every send fails, Stream gives up after maxReconnects and reports it.
func TestStreamSendErrorExhaustsRetries(t *testing.T) {
	rec := &fakeRec{failAll: true}
	useFake(t, rec)
	audio := make(chan []byte, 1)
	audio <- []byte("a")
	done := make(chan error, 1)
	go func() {
		_, err := Stream(context.Background(), Options{}, audio, Callbacks{})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("want error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stream did not give up")
	}
	if rec.sessions != maxReconnects+1 {
		t.Fatalf("sessions=%d", rec.sessions)
	}
}

func TestStreamDetailedReconnect(t *testing.T) {
	t.Run("default", func(t *testing.T) { checkReconnectRate(t, 0, 24000) })
	t.Run("negative", func(t *testing.T) { checkReconnectRate(t, -1, 24000) })
	t.Run("16kHz", func(t *testing.T) { checkReconnectRate(t, 16000, 16000) })
}

func checkReconnectRate(t *testing.T, rate, wantRate int) {
	start, end := 5, 20
	rec := &fakeRec{failOn: map[int]bool{2: true}, results: []sdk.Response{
		{Tokens: []sdk.Token{{Text: "one", IsFinal: true, StartMs: &start, EndMs: &end, Confidence: .2}, {Text: "draft"}}},
		{Tokens: []sdk.Token{{Text: " two", IsFinal: true, StartMs: &start, EndMs: &end, Speaker: "A", Language: "en", Confidence: .9}, {Text: ".", IsFinal: true}}},
	}}
	useFake(t, rec)
	audio := make(chan []byte, 2)
	audio <- make([]byte, wantRate*2/8 /* 125 ms */)
	audio <- make([]byte, wantRate*2/4 /* 250 ms */)
	close(audio)
	var seen []TimedToken
	var batches []int
	var text string
	var ranges []LowConfRange
	result, err := StreamDetailed(context.Background(), Options{SampleRate: rate, LanguageHintsStrict: true, Diarization: true}, audio, Callbacks{
		OnFinalTokens: func(tokens []TimedToken) {
			batches = append(batches, len(tokens))
			seen = append(seen, tokens...)
			tokens[0].Text = "changed"
		},
		OnFinal: func(s string, low []LowConfRange) { text += s; ranges = append(ranges, low...) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.starts) != 2 || rec.sends != 3 {
		t.Fatalf("sessions=%d sends=%d", len(rec.starts), rec.sends)
	}
	for _, opt := range rec.starts {
		if opt.SampleRate != wantRate {
			t.Errorf("session rate = %d, want %d", opt.SampleRate, wantRate)
		}
		if !opt.LanguageHintsStrict || !opt.EnableSpeakerDiarization {
			t.Fatal("missing session options")
		}
	}
	want := []TimedToken{
		{Text: "one", StartMs: 5, EndMs: 20, Confidence: .2},
		{Text: " two", StartMs: 130, EndMs: 145, Speaker: "A", Language: "en", Confidence: .9},
		{Text: ".", StartMs: 145, EndMs: 145},
	}
	if !slices.Equal(result.Tokens, want) || !slices.Equal(seen, want) || !slices.Equal(batches, []int{1, 2}) {
		t.Fatalf("tokens=%+v callback=%+v batches=%v", result.Tokens, seen, batches)
	}
	if result.Text != "one two." || text != result.Text || !slices.Equal(ranges, []LowConfRange{{Start: 0, Len: 3}}) {
		t.Fatalf("result=%q final=%q ranges=%v", result.Text, text, ranges)
	}
}
