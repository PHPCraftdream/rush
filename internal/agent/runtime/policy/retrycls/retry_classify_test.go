package retrycls

import (
	"net/http"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/store/message"
)

func providerError(status int, msg string) *fantasy.ProviderError {
	return &fantasy.ProviderError{
		StatusCode: status,
		Title:      fantasy.ErrorTitleForStatusCode(status),
		Message:    msg,
	}
}

// A 429 that is a hard quota wall is not the overload class that gets its own
// wait budget: only the momentary overload is a rate-limit error.
func TestIsRateLimitErrorExcludesQuotaWalls(t *testing.T) {
	t.Parallel()

	require.True(t, IsRateLimitError(providerError(http.StatusTooManyRequests, "The service may be temporarily overloaded")))
	require.True(t, IsRateLimitError(providerError(http.StatusTooManyRequests, "")))
	require.False(t, IsRateLimitError(providerError(http.StatusTooManyRequests, "You exceeded your quota")),
		"a quota wall is not an overload")
	require.False(t, IsRateLimitError(providerError(http.StatusTooManyRequests,
		"Usage limit reached for 5 hour. Your limit will reset at 2025-01-01T00:00:00Z")),
		"a usage limit with a reset time is not an overload")
	require.False(t, IsRateLimitError(providerError(http.StatusInternalServerError, "boom")), "only 429 counts")
	require.False(t, IsRateLimitError(http.ErrAbortHandler), "a plain error is not a provider error")
}

// ContinuationPrompt has two shapes (with and without the partial text); each
// starts with its own prefix, and IsContinuationPrompt recognizes both but not
// a genuine user turn.
func TestContinuationPromptShapesAndRecognizer(t *testing.T) {
	t.Parallel()

	noText := ContinuationPrompt("do the thing", message.Message{Role: message.Assistant, Parts: []message.ContentPart{
		message.ReasoningContent{Thinking: "thinking..."},
	}})
	require.True(t, strings.HasPrefix(noText, ContinuationPromptPrefixNoText))
	require.False(t, strings.HasPrefix(noText, ContinuationPromptPrefixPartialText),
		"with no visible text there is nothing to quote back")
	require.NotContains(t, noText, "thinking...")
	require.True(t, IsContinuationPrompt(noText))

	withText := ContinuationPrompt("do the thing", message.Message{Role: message.Assistant, Parts: []message.ContentPart{
		message.TextContent{Text: "the start of my answer"},
	}})
	require.True(t, strings.HasPrefix(withText, ContinuationPromptPrefixPartialText))
	require.Contains(t, withText, "the start of my answer")
	require.True(t, IsContinuationPrompt(withText))

	require.False(t, IsContinuationPrompt("a genuine user turn"))
}
