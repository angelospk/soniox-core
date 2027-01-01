package soniox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// AsyncModel is the Soniox v6 batch/async model for whole-file transcription.
const AsyncModel = "stt-async-v6"

const defaultAPIBase = "https://api.soniox.com"

// AsyncOptions configure a whole-file async transcription job.
type AsyncOptions struct {
	APIKey              string
	Model               string // defaults to AsyncModel ("stt-async-v6")
	Langs               []string
	LanguageHintsStrict bool
	Diarization         bool
	ContextTerms        []string
	BaseURL             string        // optional override for tests
	PollInterval        time.Duration // defaults to 1500ms
	HTTPClient          *http.Client
}

type asyncContext struct {
	Terms []string `json:"terms,omitempty"`
}

type asyncCreateReq struct {
	Model                    string        `json:"model"`
	FileID                   string        `json:"file_id"`
	LanguageHints            []string      `json:"language_hints,omitempty"`
	LanguageHintsStrict      bool          `json:"language_hints_strict,omitempty"`
	EnableSpeakerDiarization bool          `json:"enable_speaker_diarization,omitempty"`
	Context                  *asyncContext `json:"context,omitempty"`
}

type asyncIDResp struct {
	ID string `json:"id"`
}

type asyncStatusResp struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	ErrorMessage string `json:"error_message,omitempty"`
}

type asyncRawToken struct {
	Text       string  `json:"text"`
	StartMs    *int    `json:"start_ms,omitempty"`
	EndMs      *int    `json:"end_ms,omitempty"`
	Confidence float64 `json:"confidence"`
	Speaker    string  `json:"speaker,omitempty"`
	Language   string  `json:"language,omitempty"`
}

type asyncTranscriptResp struct {
	Text   string          `json:"text"`
	Tokens []asyncRawToken `json:"tokens"`
}

// AsyncFile uploads a local audio file to the Soniox Async REST API, runs a whole-file
// transcription job (preserving full audio context and unified speaker IDs), fetches
// the timed tokens, and cleans up the remote file and transcription record.
func AsyncFile(ctx context.Context, path string, opt AsyncOptions) (StreamResult, error) {
	if strings.TrimSpace(opt.APIKey) == "" {
		return StreamResult{}, fmt.Errorf("soniox async: missing API key")
	}
	base := strings.TrimRight(opt.BaseURL, "/")
	if base == "" {
		base = defaultAPIBase
	}
	model := opt.Model
	if model == "" {
		model = AsyncModel
	}
	poll := opt.PollInterval
	if poll <= 0 {
		poll = 1500 * time.Millisecond
	}
	client := opt.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Minute}
	}

	// 1. Upload audio file.
	fileID, err := asyncUploadFile(ctx, client, base, opt.APIKey, path)
	if err != nil {
		return StreamResult{}, err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = asyncDelete(cleanCtx, client, base+"/v1/files/"+fileID, opt.APIKey)
	}()

	// 2. Create transcription job.
	reqBody := asyncCreateReq{
		Model:                    model,
		FileID:                   fileID,
		LanguageHints:            opt.Langs,
		LanguageHintsStrict:      opt.LanguageHintsStrict,
		EnableSpeakerDiarization: opt.Diarization,
	}
	if len(opt.ContextTerms) > 0 {
		reqBody.Context = &asyncContext{Terms: opt.ContextTerms}
	}
	txID, err := asyncCreateTranscription(ctx, client, base, opt.APIKey, reqBody)
	if err != nil {
		return StreamResult{}, err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = asyncDelete(cleanCtx, client, base+"/v1/transcriptions/"+txID, opt.APIKey)
	}()

	// 3. Poll until completed.
	for {
		st, err := asyncGetStatus(ctx, client, base, opt.APIKey, txID)
		if err != nil {
			return StreamResult{}, err
		}
		switch st.Status {
		case "completed":
			return asyncGetTranscript(ctx, client, base, opt.APIKey, txID)
		case "error", "failed":
			msg := st.ErrorMessage
			if msg == "" {
				msg = st.Status
			}
			return StreamResult{}, fmt.Errorf("soniox async job %s failed: %s", txID, msg)
		}
		select {
		case <-ctx.Done():
			return StreamResult{}, ctx.Err()
		case <-time.After(poll):
		}
	}
}

func asyncUploadFile(ctx context.Context, client *http.Client, base, key, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("soniox async open: %w", err)
	}
	defer f.Close()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		part, err := mw.CreateFormFile("file", filepath.Base(path))
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if _, err := io.Copy(part, f); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.CloseWithError(mw.Close())
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/files", pr)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("soniox async upload: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("soniox async upload HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out asyncIDResp
	if err := json.Unmarshal(body, &out); err != nil || out.ID == "" {
		return "", fmt.Errorf("soniox async upload: unexpected response %q", string(body))
	}
	return out.ID, nil
}

func asyncCreateTranscription(ctx context.Context, client *http.Client, base, key string, payload asyncCreateReq) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/transcriptions", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("soniox async create: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("soniox async create HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out asyncIDResp
	if err := json.Unmarshal(body, &out); err != nil || out.ID == "" {
		return "", fmt.Errorf("soniox async create: unexpected response %q", string(body))
	}
	return out.ID, nil
}

func asyncGetStatus(ctx context.Context, client *http.Client, base, key, txID string) (asyncStatusResp, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/transcriptions/"+txID, nil)
	if err != nil {
		return asyncStatusResp{}, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return asyncStatusResp{}, fmt.Errorf("soniox async status: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return asyncStatusResp{}, fmt.Errorf("soniox async status HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out asyncStatusResp
	if err := json.Unmarshal(body, &out); err != nil {
		return asyncStatusResp{}, fmt.Errorf("soniox async status decode: %w", err)
	}
	return out, nil
}

func asyncGetTranscript(ctx context.Context, client *http.Client, base, key, txID string) (StreamResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/transcriptions/"+txID+"/transcript", nil)
	if err != nil {
		return StreamResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return StreamResult{}, fmt.Errorf("soniox async transcript: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return StreamResult{}, fmt.Errorf("soniox async transcript HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out asyncTranscriptResp
	if err := json.Unmarshal(body, &out); err != nil {
		return StreamResult{}, fmt.Errorf("soniox async transcript decode: %w", err)
	}
	tokens := make([]TimedToken, 0, len(out.Tokens))
	var sb strings.Builder
	lastEnd := 0
	for _, tk := range out.Tokens {
		sb.WriteString(tk.Text)
		s := lastEnd
		e := lastEnd
		if tk.StartMs != nil {
			s = *tk.StartMs
		}
		if tk.EndMs != nil {
			e = *tk.EndMs
		} else if tk.StartMs != nil {
			e = s
		}
		if e < s {
			e = s
		}
		if e > lastEnd {
			lastEnd = e
		}
		tokens = append(tokens, TimedToken{
			Text:       tk.Text,
			StartMs:    s,
			EndMs:      e,
			Confidence: tk.Confidence,
			Speaker:    tk.Speaker,
			Language:   tk.Language,
			Segment:    1,
		})
	}
	text := out.Text
	if text == "" {
		text = sb.String()
	}
	return StreamResult{Text: text, Tokens: tokens}, nil
}

func asyncDelete(ctx context.Context, client *http.Client, url, key string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return nil
}
