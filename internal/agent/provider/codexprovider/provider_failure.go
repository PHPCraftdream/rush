package codexprovider

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/session/heartbeat"
)

type codexFailure struct {
	Message string `json:"message"`
	Code    string `json:"code"`
	Type    string `json:"type"`
}

// maxStreamFailureRunes bounds a provider message that ends in the session.
const maxStreamFailureRunes = 512

// policyRefusalTitle marks a request the provider refused by its policy. Such
// an error is never retried by rush, whatever its code.
const policyRefusalTitle = "Provider refused the request"

func (f codexFailure) empty() bool { return f.Message == "" && f.Code == "" && f.Type == "" }

func (f codexFailure) policyRefusal() bool {
	return f.Code == "cyber_policy" || f.Type == "cyber_policy" ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(f.Message)), "request blocked")
}

// streamMessage is the provider's own code and message on one line, without
// credentials and bounded. The raw event stays in ResponseBody only.
func (f codexFailure) streamMessage() string {
	message := codexFailureMessage(f, "the provider gave no reason")
	return heartbeat.RedactText(strings.Join(strings.Fields(message), " "), maxStreamFailureRunes)
}

// codexFailureEvent is an error or response.failed event of either shape.
type codexFailureEvent struct {
	Type     string       `json:"type"`
	Code     string       `json:"code"`
	Message  string       `json:"message"`
	Error    codexFailure `json:"error"`
	Response struct {
		Error codexFailure `json:"error"`
	} `json:"response"`
}

func decodeCodexEvent(data []byte) (event codexFailureEvent, err error) {
	err = json.Unmarshal(data, &event)
	return event, err
}

func (e codexFailureEvent) reason() codexFailure {
	switch {
	case !e.Error.empty():
		return e.Error
	case e.Type == "response.failed":
		return e.Response.Error
	case e.Type == "error":
		return codexFailure{Code: e.Code, Message: e.Message}
	}
	return codexFailure{}
}

// codexEventFailure is the reason in an event, also in one of a partly wrong shape.
func codexEventFailure(data []byte) codexFailure {
	event, _ := decodeCodexEvent(data)
	return event.reason()
}

// PolicyRefusalEvent reports a failure event in which the provider refuses the
// request by its policy.
func PolicyRefusalEvent(data []byte) bool { return codexEventFailure(data).policyRefusal() }

func codexFailureMessage(failure codexFailure, fallback string) string {
	message := failure.Message
	if message == "" {
		message = fallback
	}
	code := failure.Code
	if code == "" {
		code = failure.Type
	}
	if code != "" {
		message = code + ": " + message
	}
	return message
}

func codexEventHasOutput(event map[string]json.RawMessage) bool {
	if rawHasOutputValue(event["item"]) || rawHasOutputValue(event["output_item"]) || rawHasOutputValue(event["output"]) || rawHasOutputValue(event["usage"]) || rawHasOutputValue(event["output_text"]) || rawHasOutputValue(event["text"]) || rawHasOutputValue(event["reasoning"]) || rawHasOutputValue(event["encrypted_content"]) || rawHasOutputValue(event["content"]) || rawHasOutputValue(event["summary"]) || rawHasOutputValue(event["arguments"]) || rawHasOutputValue(event["delta"]) {
		return true
	}
	var response map[string]json.RawMessage
	if len(event["response"]) == 0 || json.Unmarshal(event["response"], &response) != nil {
		return len(event["response"]) > 0 && string(event["response"]) != "null"
	}
	if rawHasOutputValue(response["item"]) || rawHasOutputValue(response["output_item"]) || rawHasOutputValue(response["output"]) || rawHasOutputValue(response["usage"]) || rawHasOutputValue(response["output_text"]) || rawHasOutputValue(response["encrypted_content"]) || rawHasOutputValue(response["content"]) || rawHasOutputValue(response["summary"]) || rawHasOutputValue(response["arguments"]) || rawHasOutputValue(response["delta"]) {
		return true
	}
	return rawHasOutputValue(response["reasoning"]) && !codexReasoningOptions(response["reasoning"]) ||
		rawHasOutputValue(response["text"]) && !codexTextOptions(response["text"])
}

func codexReasoningOptions(raw json.RawMessage) bool {
	var options map[string]json.RawMessage
	if json.Unmarshal(raw, &options) != nil || len(options) == 0 {
		return false
	}
	for key, value := range options {
		var choices []string
		switch key {
		case "effort":
			choices = wireEfforts
		case "summary", "generate_summary":
			choices = []string{"auto", "concise", "detailed"}
		default:
			return false
		}
		if !codexStringOption(value, choices...) {
			return false
		}
	}
	return true
}

func codexTextOptions(raw json.RawMessage) bool {
	var options map[string]json.RawMessage
	if json.Unmarshal(raw, &options) != nil || len(options) == 0 {
		return false
	}
	for key, value := range options {
		switch key {
		case "format":
			var format map[string]json.RawMessage
			if json.Unmarshal(value, &format) != nil || len(format) != 1 {
				return false
			}
			var formatType string
			if json.Unmarshal(format["type"], &formatType) != nil || formatType != "text" {
				return false
			}
		case "verbosity":
			if !codexStringOption(value, "low", "medium", "high") {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func codexStringOption(raw json.RawMessage, choices ...string) bool {
	if strings.TrimSpace(string(raw)) == "null" {
		return true
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	for _, choice := range choices {
		if value == choice {
			return true
		}
	}
	return false
}

func codexErrorEventHasKnownShape(event map[string]json.RawMessage) bool {
	for key, value := range event {
		switch key {
		case "type", "message":
			if !isJSONString(value) {
				return false
			}
		case "code":
			if !isJSONString(value) {
				return false
			}
		case "param":
			if strings.TrimSpace(string(value)) != "null" && !isJSONString(value) {
				return false
			}
		case "sequence_number":
			var sequence int64
			if json.Unmarshal(value, &sequence) != nil || sequence < 0 {
				return false
			}
		case "error":
			var failure map[string]json.RawMessage
			if json.Unmarshal(value, &failure) != nil || failure == nil || len(failure) == 0 || event["code"] != nil || event["message"] != nil || event["param"] != nil {
				return false
			}
			for key, nestedValue := range failure {
				switch key {
				case "code", "type", "message":
					if !isJSONString(nestedValue) {
						return false
					}
				case "param":
					if strings.TrimSpace(string(nestedValue)) != "null" && !isJSONString(nestedValue) {
						return false
					}
				default:
					return false
				}
			}
		default:
			return false
		}
	}
	return event["error"] != nil || event["code"] != nil
}

func isJSONString(raw json.RawMessage) bool {
	return len(bytes.TrimSpace(raw)) > 0 && bytes.TrimSpace(raw)[0] == '"'
}

func rawHasOutputValue(raw json.RawMessage) bool {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return false
	}
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) == nil {
		return len(values) > 0
	}
	return true
}

func isContextLengthExceeded(failure codexFailure) bool {
	return failure.Code == "context_length_exceeded" || failure.Type == "context_length_exceeded"
}

func codexStreamFailure(data []byte, safeBeforeOutput ...bool) error {
	failure, decodeErr := decodeCodexEvent(data)
	selected := failure.reason()
	code := selected.Code
	if code == "" {
		code = selected.Type
	}
	providerErr := &fantasy.ProviderError{
		Message: selected.streamMessage(),
		Title:   "Codex response error", StatusCode: streamFailureStatus(code),
		URL: responsesURL, ResponseBody: append([]byte(nil), data...),
		ContextTooLargeErr: isContextLengthExceeded(selected),
	}
	if selected.policyRefusal() {
		providerErr.Title, providerErr.StatusCode = policyRefusalTitle, 0
		providerErr.Message += " (rush does not repeat a refused request; sending it again unchanged is your decision)"
		return providerErr
	}
	certifiedBeforeOutput := false
	if len(safeBeforeOutput) > 0 && safeBeforeOutput[0] && decodeErr == nil && (failure.Type == "response.failed" || failure.Type == "error") {
		var event map[string]json.RawMessage
		if json.Unmarshal(data, &event) != nil {
			return providerErr
		}
		certifiedBeforeOutput = !codexEventHasOutput(event)
		if failure.Type == "error" {
			certifiedBeforeOutput = certifiedBeforeOutput && codexErrorEventHasKnownShape(event)
		}
	}
	if certifiedBeforeOutput && providerErr.IsContextTooLarge() {
		return &safeContextRejection{ProviderError: providerErr}
	}
	if certifiedBeforeOutput && providerErr.StatusCode != 0 {
		return &safeRefusal{ProviderError: providerErr}
	}
	return providerErr
}

// safeRefusal is an overload, rate-limit or server error sent before any
// output: retrying it duplicates nothing.
type safeRefusal struct{ *fantasy.ProviderError }

func (e *safeRefusal) Unwrap() error { return e.ProviderError }

type safeContextRejection struct{ *fantasy.ProviderError }

func (e *safeContextRejection) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.ProviderError
}

func (e *safeContextRejection) CodexContextRejectedBeforeOutput() bool {
	return e != nil && e.IsContextTooLarge()
}

// webSocketStreamFailure turns a stream-consumer error into the terminal error
// for a Codex WebSocket exchange. The request was already sent, so every result
// except a certified pre-output rejection or refusal stays non-replayable. A
// reason the provider stated is shown also after accepted output.
func webSocketStreamFailure(conn WebSocketConnection, err error, acceptedOutput bool) error {
	var rejection *safeContextRejection
	var refusal *safeRefusal
	if !acceptedOutput && (errors.As(err, &rejection) || errors.As(err, &refusal)) {
		// The server rejected the request before any output: retire the
		// connection (clearing delta state) but keep the certified error so
		// the agent can recover with a full frame on a fresh connection.
		_ = conn.Close()
		return err
	}
	terminal := conn.Abort(err)
	var providerErr *fantasy.ProviderError
	if errors.As(err, &providerErr) && providerErr != nil && !codexEventFailure(providerErr.ResponseBody).empty() {
		view := nonRetryableProviderView(providerErr)
		if acceptedOutput {
			view.ContextTooLargeErr = false // compaction would generate the accepted output again
		}
		return &webSocketProviderFailure{terminal: terminal, provider: view}
	}
	return terminal
}

// PublicResponsesFailure joins the server's `error` or `response.failed` event
// of a public Responses WebSocket exchange with its no-replay terminal error.
func PublicResponsesFailure(terminal error, event []byte, url string) error {
	var providerErr *fantasy.ProviderError
	if !errors.As(codexStreamFailure(event), &providerErr) || codexEventFailure(event).empty() {
		return terminal
	}
	view := nonRetryableProviderView(providerErr)
	view.URL = url
	if view.Title != policyRefusalTitle {
		view.Title = "Responses error"
	}
	return &webSocketProviderFailure{terminal: terminal, provider: view}
}

// PublicResponsesRefusal returns the retryable error of an overload, rate-limit
// or server error event that carries no output; nil for every other event.
func PublicResponsesRefusal(event []byte, url string) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(event, &fields) != nil {
		return nil
	}
	// The public `error` event also carries the HTTP status.
	delete(fields, "status")
	shaped, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	var refusal *safeRefusal
	if !errors.As(codexStreamFailure(shaped, true), &refusal) {
		return nil
	}
	refusal.Title, refusal.URL, refusal.ResponseBody = "Responses error", url, append([]byte(nil), event...)
	return refusal
}

// webSocketProviderFailure keeps the no-replay terminal error while exposing a
// provider verdict for limit/context classification.
type webSocketProviderFailure struct {
	terminal error
	provider *fantasy.ProviderError
}

func (e *webSocketProviderFailure) Error() string { return e.provider.Error() }

func (e *webSocketProviderFailure) Unwrap() []error {
	if e.terminal == nil {
		return []error{e.provider}
	}
	return []error{e.terminal, e.provider}
}

func (e *webSocketProviderFailure) RetrySafe() bool { return false }
func (e *webSocketProviderFailure) NoReplay() bool  { return true }

// nonRetryableProviderView copies err minus every signal Fantasy's retry
// middleware reads, so visibility to errors.As cannot re-send the frame.
func nonRetryableProviderView(err *fantasy.ProviderError) *fantasy.ProviderError {
	view := *err
	view.Cause = nil
	view.TransientError = false
	view.ResponseHeaders = nil
	switch {
	case view.StatusCode == http.StatusRequestTimeout, view.StatusCode == http.StatusConflict,
		view.StatusCode == http.StatusTooManyRequests, view.StatusCode >= http.StatusInternalServerError:
		view.StatusCode = 0
	}
	return &view
}
