package deepai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SignInURL returns the same browser sign-in URL as the desktop client.
//
// Matches desktop 0.3.50–0.3.53 (deepAISignInUrl):
//   - the two production domains (api.deepai.org / api2.deepai.org) are both pinned to api.deepai.org;
//     non-production overrides (local tests / self-hosted proxies) keep c.Origin as-is;
//   - when challenge is non-empty, add both PKCE params:
//     `code_challenge=<S256(verifier)>&code_challenge_method=S256`.
func (c *Client) SignInURL(state string, port int, challenge string) string {
	u := SignInOrigin(c.Origin) + ModelBasePath + PathSignIn
	q := url.Values{}
	q.Set("state", state)
	q.Set("port", fmt.Sprintf("%d", port))
	if challenge != "" {
		q.Set(PKCEParamChallenge, challenge)
		q.Set(PKCEMethodParam, PKCEMethodS256)
	}
	return u + "?" + q.Encode()
}

// exchangeRetryBase / exchangeMaxRetries match desktop 0.3.53 requestSignInExchange:
// PKCE v2 redemption may be idempotently retried up to 2 times (3 attempts total), backoff min(2s, 500ms*(attempt+1)).
// Defined as package vars so tests can shorten the waits.
var (
	exchangeRetryBase    = 500 * time.Millisecond
	exchangeMaxRetryWait = 2 * time.Second
)

const exchangeMaxRetries = 2

func exchangeRetryableStatus(status int) bool {
	switch status {
	case http.StatusConflict,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	}
	return false
}

func waitExchangeBackoff(ctx context.Context, attempt int) error {
	wait := exchangeRetryBase * time.Duration(attempt+1)
	if wait > exchangeMaxRetryWait {
		wait = exchangeMaxRetryWait
	}
	if wait <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ExchangeCode exchanges the code from the desktop login callback for an API Key.
//
// Matches desktop 0.3.53 (requestSignInExchange):
//   - when verifier is non-empty (PKCE), prefer `/desktop_auth/exchange/v2/`:
//     a first-round 404 immediately falls back to `/desktop_auth/exchange/`;
//     409 / 500 / 502 / 503 / 504 or transient transport errors retry up to 2 times (3 attempts total);
//   - when verifier is empty, hit the old path `/desktop_auth/exchange/` directly with no 409/5xx retry
//     (the old endpoint consumes the code once; blind retries would overwrite the real result).
func (c *Client) ExchangeCode(ctx context.Context, code, verifier string) (*Credentials, error) {
	payload := map[string]string{"code": code}
	if verifier != "" {
		payload[PKCEParamVerifier] = verifier
	}
	body, _ := json.Marshal(payload)

	recoverable := verifier != ""
	var (
		status   int
		respBody []byte
	)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		path := PathExchange
		if recoverable {
			path = PathExchangeV2
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ModelURL(path), bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.do(req)
		if err != nil {
			if recoverable && attempt < exchangeMaxRetries && IsTransient(err) && ctx.Err() == nil {
				if werr := waitExchangeBackoff(ctx, attempt); werr != nil {
					return nil, werr
				}
				continue
			}
			return nil, err
		}

		// First round to v2/ returns 404: upstream has no v2 yet or a test stub only mounts the old path; fall back immediately with no backoff.
		if recoverable && attempt == 0 && resp.StatusCode == http.StatusNotFound {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			recoverable = false
			continue
		}
		// The idempotent v2 path on 409 / 5xx: retry at most 2 times.
		if recoverable && attempt < exchangeMaxRetries && exchangeRetryableStatus(resp.StatusCode) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if werr := waitExchangeBackoff(ctx, attempt); werr != nil {
				return nil, werr
			}
			continue
		}

		status = resp.StatusCode
		respBody, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if err != nil {
			if recoverable && attempt < exchangeMaxRetries && IsTransient(err) && ctx.Err() == nil {
				if werr := waitExchangeBackoff(ctx, attempt); werr != nil {
					return nil, werr
				}
				continue
			}
			return nil, err
		}
		break
	}

	if status/100 != 2 {
		return nil, &HTTPError{Op: "login key exchange", Status: status, Body: respBody}
	}
	var out struct {
		APIKey   string `json:"api_key"`
		Username string `json:"username"`
		IsPro    bool   `json:"is_pro"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("failed to parse login response: %w", err)
	}
	if out.APIKey == "" || strings.ContainsAny(out.APIKey, "\r\n") {
		return nil, errors.New("login response missing a valid API Key")
	}
	return &Credentials{APIKey: out.APIKey, Username: out.Username, IsPro: out.IsPro}, nil
}
