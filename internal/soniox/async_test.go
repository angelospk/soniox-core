package soniox

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestAsyncFileEndToEnd(t *testing.T) {
	var (
		mu         sync.Mutex
		gotTerms   []string
		gotModel   string
		pollCount  int
		deletedF   bool
		deletedTx  bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/files":
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "file-1"})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/files/file-1":
			deletedF = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/transcriptions":
			var req asyncCreateReq
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			gotModel = req.Model
			if req.Context != nil {
				gotTerms = slices.Clone(req.Context.Terms)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "tx-1"})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/transcriptions/tx-1":
			deletedTx = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/transcriptions/tx-1":
			pollCount++
			st := "processing"
			if pollCount >= 2 {
				st = "completed"
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "tx-1", "status": st})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/transcriptions/tx-1/transcript":
			_, _ = w.Write([]byte(`{"text":"Billie.","tokens":[{"text":"Billie","start_ms":20000,"end_ms":20400,"confidence":0.99,"speaker":"1"},{"text":".","confidence":1.0,"speaker":"1"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := filepath.Join(t.TempDir(), "sample.wav")
	if err := os.WriteFile(tmp, []byte("RIFFfake"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := AsyncFile(context.Background(), tmp, AsyncOptions{
		APIKey:       "test-key",
		Langs:        []string{"en"},
		Diarization:  true,
		ContextTerms: []string{"Billie", "Viktor"},
		BaseURL:      srv.URL,
		PollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("AsyncFile: %v", err)
	}
	if gotModel != AsyncModel {
		t.Errorf("model = %q, want %q", gotModel, AsyncModel)
	}
	if !slices.Equal(gotTerms, []string{"Billie", "Viktor"}) {
		t.Errorf("terms = %v, want [Billie Viktor]", gotTerms)
	}
	if res.Text != "Billie." || len(res.Tokens) != 2 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Tokens[1].StartMs != 20400 || res.Tokens[1].EndMs != 20400 || res.Tokens[1].Segment != 1 {
		t.Errorf("untimed punct token = %+v, want 20400..20400 seg=1", res.Tokens[1])
	}
	if !deletedF || !deletedTx {
		t.Errorf("cleanup missing: deletedF=%v deletedTx=%v", deletedF, deletedTx)
	}
}
