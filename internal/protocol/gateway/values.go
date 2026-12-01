package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"time"

	"autodeepai/internal/platform/jsonx"
)

// newID generates a protocol-level ID of the form <prefix>_<24 hex>.
//
// Only for "placeholder ids both client and upstream accept" (msg_ / resp_ / rs_ / fc_):
// they are not deduped nor globally unique, so 12 random bytes suffice.
//
// Deliberately not calling deepai.RandomHex: the protocol layer should not depend on the "upstream client
// package" for one random string (that drags transport/account semantics into a pure layer). On random failure it degrades to
// a timestamp — ids are only for display, so responses must not be interrupted for them.
func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return prefix + "_" + strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// This layer only does loose "take values from JSON": upstream field types are unstable,
// missing values become zero, and one wrong field shape never fails the whole request.

// ClientError is an "invalid request" error (mapped to 4xx).
//
// Distinguish from upstream errors: it is not a deepai.HTTPError, so callers decide whether to
// return 400 or 502.
type ClientError struct{ Message string }

func (e *ClientError) Error() string { return e.Message }

// ErrNoMessages means there are no usable messages after conversion.
var ErrNoMessages = &ClientError{Message: "input must not be empty"}

// StatefulParamError means the request depends on **upstream-saved response state**.
//
// Typical fields: `previous_response_id` (continue a turn), `conversation` (server session),
// and `item_reference` in `input` (reference a stored item).
// Such requests can only be fulfilled by upstream /responses; when the gateway translates Responses to Chat Completions
// it cannot rebuild that state, and **silently ignoring fields truncates the dialogue to one Q&A** (users perceive
// "model amnesia"), so it must error explicitly.
type StatefulParamError struct {
	// Param is the field name that triggered the rejection.
	Param string
}

func (e *StatefulParamError) Error() string {
	return "`" + e.Param + "` depends on upstream-saved response state, but this model uses the chat/completions " +
		"synthesis path (stateless): put the full history into `input` and resend, or use a model with api=openai-responses"
}

// StatefulParam returns the first "needs upstream state" field name (empty if none).
//
// Only forms that really carry state count: an empty `previous_response_id` / empty `conversation`
// equal omission, so do not reject because a client habitually sends null.
func StatefulParam(payload map[string]any) string {
	if jsonx.StrOf(payload["previous_response_id"]) != "" {
		return "previous_response_id"
	}
	switch c := payload["conversation"].(type) {
	case string:
		if c != "" {
			return "conversation"
		}
	case map[string]any:
		if len(c) > 0 {
			return "conversation"
		}
	}
	if items, ok := payload["input"].([]any); ok {
		for _, it := range items {
			if m, ok := it.(map[string]any); ok && jsonx.StrOf(m["type"]) == "item_reference" {
				return "item_reference"
			}
		}
	}
	return ""
}
