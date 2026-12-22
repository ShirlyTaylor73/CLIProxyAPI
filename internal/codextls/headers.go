package codextls

import "strings"

// Header orders captured from the official client. The WebSocket library keeps
// canonical casing for the upgrade headers; every other header is lowercase.
var (
	websocketHeaderOrder = []string{
		"Host", "Connection", "Upgrade", "Sec-WebSocket-Version", "Sec-WebSocket-Key",
		"chatgpt-account-id", "authorization", "user-agent", "originator", "openai-beta", "version",
		"x-codex-turn-state", "x-codex-turn-metadata",
		"x-codex-exclude-stream-fields", "x-codex-exclude", "x-codex-beta-features",
		"x-client-request-id", "session-id", "thread-id", "x-codex-window-id",
	}
	websocketTrailingHeaders = []string{"sec-websocket-extensions"}

	inferenceHeaderOrder = []string{
		"version",
		"x-codex-exclude-stream-fields", "x-codex-exclude", "x-codex-beta-features",
		"x-codex-turn-state", "x-codex-window-id", "x-codex-turn-metadata",
		"x-openai-internal-codex-responses-lite",
		"x-client-request-id", "session-id", "thread-id",
		"accept", "content-type", "content-encoding",
		"authorization", "chatgpt-account-id", "originator", "user-agent",
	}
	queryHeaderOrder = []string{
		"version", "originator", "user-agent", "authorization", "chatgpt-account-id", "accept", "content-type",
	}
	trailingHeaders = []string{"accept-encoding", "host", "content-length"}
)

func websocketHeaders(string, string) (leading, trailing []string) {
	return websocketHeaderOrder, websocketTrailingHeaders
}

func httpHeaders(method, requestTarget string) (leading, trailing []string) {
	if method == "POST" && strings.HasPrefix(requestTarget, "/backend-api/codex/") {
		return inferenceHeaderOrder, trailingHeaders
	}
	return queryHeaderOrder, trailingHeaders
}
