package deepai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
)

// FetchModels fetches the upstream model catalog (an Api-Key has been required since 2026-11-14).
//
// When acct is non-nil it carries that account's Key; when acct is nil it still sends
// an anonymous request (only for keyless connectivity probes).
func (c *Client) FetchModels(ctx context.Context, acct *Account) ([]Model, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.ModelURL(PathModels), nil)
	if err != nil {
		return nil, "", err
	}
	c.commonHeaders(req, acct)

	resp, err := c.do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode/100 != 2 {
		return nil, "", &HTTPError{Op: "model catalog", Status: resp.StatusCode, Body: body}
	}

	var payload struct {
		Models  []Model `json:"models"`
		Default string  `json:"default"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, "", fmt.Errorf("failed to parse model catalog: %w", err)
	}
	models := make([]Model, 0, len(payload.Models))
	seen := map[string]bool{}
	for _, m := range payload.Models {
		if m.ID == "" || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		if m.Input == nil {
			m.Input = []string{"text"}
		}
		models = append(models, m)
	}
	if len(models) == 0 {
		return nil, "", errors.New("upstream model catalog is empty")
	}
	def := payload.Default
	if def == "" {
		def = models[0].ID
	}
	return models, def, nil
}

// OpenModel issues one inference request and returns the unread response.
//
// path is PathChat or PathResponses; affinity is passed through as X-Session-Affinity.
func (c *Client) OpenModel(ctx context.Context, acct *Account, path string, body []byte, affinity string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ModelURL(path), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.commonHeaders(req, acct)
	// The desktop records lastRelayAt before relaying inference; the heartbeat pi field comes from it.
	c.markRelay(acct)
	if affinity != "" {
		req.Header.Set(HeaderAffinity, affinity)
	}
	// 0.3.52 lane 8: model calls carry a "request tag" self-proof (omitted when helper
	// unavailable / mode off / no valid nonce).
	if proof := c.proofCallValue(acct, body); proof != "" {
		req.Header.Set(HeaderProof, proof)
	}
	return c.do(req)
}

// Theos queries the account's free quota / balance (also serving as the check-in channel).
func (c *Client) Theos(ctx context.Context, acct *Account) (*Allowance, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.ModelURL(PathTheos), nil)
	if err != nil {
		return nil, err
	}
	c.commonHeaders(req, acct)
	c.applyCheckInHeaders(req, acct)
	sentNonce := req.Header.Get(HeaderCheckIn)
	// 0.3.52 lane 8: /theos carries a "check-in proof" self-proof (with the nonce about to be echoed in the input).
	if proof := c.proofCheckInValue(acct, sentNonce); proof != "" {
		req.Header.Set(HeaderProof, proof)
	}

	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// A nonce on the request means this is an echo: check-in complete (a 403 refusal counts too).
	c.markAcked(acct, sentNonce)
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes))
	if err != nil {
		return nil, err
	}
	// Consume the check-in challenge whether success or refusal: upstream also issues it in a 403.
	c.captureCheckIn(acct, body)
	if resp.StatusCode/100 != 2 {
		httpErr := &HTTPError{Op: "Theos query", Status: resp.StatusCode, Body: body}
		if httpErr.CheckInRefused() {
			c.lockCheckIn(acct, CheckInRefusedLock)
		}
		return nil, httpErr
	}
	var out Allowance
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("failed to parse Theos response: %w", err)
	}
	out.CheckedAt = time.Now().Unix()
	if out.LaneVersion > 0 && c.LaneHook != nil {
		c.LaneHook(out.LaneVersion)
	}
	return &out, nil
}

// UsageSummary queries the account subscription / usage (keeps the Node fetch node UA, does not override with DesktopUserAgent).
func (c *Client) UsageSummary(ctx context.Context, acct *Account) (*UsageSummary, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.RootURL(PathUsageSummary), nil)
	if err != nil {
		return nil, err
	}
	c.commonHeaders(req, acct)

	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, &HTTPError{Op: "usage query", Status: resp.StatusCode, Body: body}
	}
	var out UsageSummary
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("failed to parse usage response: %w", err)
	}
	return &out, nil
}

// WebSearch calls the upstream web search capability.
func (c *Client) WebSearch(ctx context.Context, acct *Account, payload []byte) ([]byte, error) {
	return c.postJSON(ctx, acct, PathWebSearch, payload, "web search")
}

// FindService calls the upstream service recommendation capability.
func (c *Client) FindService(ctx context.Context, acct *Account, payload []byte) ([]byte, error) {
	return c.postJSON(ctx, acct, PathFindService, payload, "service search")
}

func (c *Client) postJSON(ctx context.Context, acct *Account, path string, payload []byte, op string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ModelURL(path), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	c.commonHeaders(req, acct)

	resp, err := c.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, &HTTPError{Op: op, Status: resp.StatusCode, Body: body}
	}
	return body, nil
}

// Transcribe forwards audio to the upstream speech-to-text endpoint.
func (c *Client) Transcribe(ctx context.Context, acct *Account, filename, contentType string, data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("audio content is empty")
	}
	if len(data) > 8<<20 {
		return "", errors.New("audio exceeds 8 MB")
	}
	if filename == "" {
		filename = "rec.webm"
	}
	if contentType == "" {
		contentType = "audio/webm"
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="voiceRecording"; filename="%s"`, escapeQuotes(filename)))
	h.Set("Content-Type", contentType)
	part, err := mw.CreatePart(h)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(data); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.RootURL(PathSpeechToText), &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if acct != nil {
		req.Header.Set("api-key", acct.APIKey)
	}

	resp, err := c.do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode/100 != 2 {
		return "", &HTTPError{Op: "speech-to-text", Status: resp.StatusCode, Body: body}
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("failed to parse transcription response: %w", err)
	}
	if strings.TrimSpace(out.Text) == "" {
		return "", errors.New("upstream returned no transcription text")
	}
	return strings.TrimSpace(out.Text), nil
}

func escapeQuotes(s string) string {
	return strings.NewReplacer("\\", "\\\\", `"`, "\\\"").Replace(s)
}
