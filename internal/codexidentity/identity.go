// Package codexidentity decides which Codex client an OpenAI account request claims
// to come from, and keeps User-Agent, Originator and Version consistent.
package codexidentity

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

const (
	defaultOriginator = "codex_cli_rs"
	// The platform matches the Linux ClientHello profiles in internal/codextls.
	defaultPlatform = "(Ubuntu 24.4.0; x86_64) xterm-256color"
	// minPassthroughVersion is the oldest official client forwarded unchanged.
	minPassthroughVersion = "0.144.0"
)

// Endpoint selects which identity headers the official client sends.
type Endpoint int

const (
	// EndpointOther is not an OpenAI account endpoint and is never changed.
	EndpointOther Endpoint = iota
	// EndpointCodex is chatgpt.com/backend-api/codex/*.
	EndpointCodex
	// EndpointWham is chatgpt.com/backend-api/wham/*.
	EndpointWham
	// EndpointAuth is auth.openai.com.
	EndpointAuth
	// EndpointRealtime is api.openai.com/v1/{realtime,live}*.
	EndpointRealtime
)

// EndpointForURL classifies an upstream URL.
func EndpointForURL(target *url.URL) Endpoint {
	if target == nil {
		return EndpointOther
	}
	under := func(prefix string) bool {
		return target.Path == prefix || strings.HasPrefix(target.Path, prefix+"/")
	}
	switch strings.ToLower(target.Hostname()) {
	case "chatgpt.com":
		if under("/backend-api/codex") {
			return EndpointCodex
		}
		if under("/backend-api/wham") {
			return EndpointWham
		}
	case "auth.openai.com":
		return EndpointAuth
	case "api.openai.com":
		if under("/v1/realtime") || under("/v1/live") {
			return EndpointRealtime
		}
	}
	return EndpointOther
}

// Identity is one self-consistent client identity.
type Identity struct {
	UserAgent  string
	Originator string
	// Version is empty when a configured User-Agent does not name one.
	Version string
	// Rewritten reports that the identity replaces the one the client sent.
	Rewritten bool
}

// Default returns the identity for requests that have no downstream client. A
// configured User-Agent takes precedence over the built-in one.
func Default(cfg *config.Config) Identity {
	if locked := lockedUserAgent(cfg); locked != "" {
		product, version := parseUserAgent(locked)
		return Identity{UserAgent: locked, Originator: product, Version: version, Rewritten: true}
	}
	version := LatestVersion()
	return Identity{
		UserAgent:  defaultOriginator + "/" + version + " " + defaultPlatform,
		Originator: defaultOriginator,
		Version:    version,
		Rewritten:  true,
	}
}

// Resolve returns the identity for a request made on behalf of a client that sent
// headers. ok is false when the identity must be left as it is, which happens in
// passthrough mode or when cloaking is disabled for the credential.
func Resolve(cfg *config.Config, cloakingDisabled bool, headers http.Header) (identity Identity, ok bool) {
	mode := ""
	if cfg != nil {
		mode = cfg.Codex.IdentityMode
	}
	if cloakingDisabled || mode == config.CodexIdentityPassthrough {
		return Identity{}, false
	}
	if mode != config.CodexIdentityEnforce && lockedUserAgent(cfg) == "" {
		userAgent := strings.TrimSpace(headers.Get("User-Agent"))
		if version, official := officialClientVersion(userAgent, strings.TrimSpace(headers.Get("Originator"))); official {
			product, _ := parseUserAgent(userAgent)
			return Identity{UserAgent: userAgent, Originator: product, Version: version}, true
		}
	}
	return Default(cfg), true
}

// ClientVersion returns the client version for protocol fields that require one.
func ClientVersion(cfg *config.Config) string {
	if version := Default(cfg).Version; version != "" {
		return version
	}
	return LatestVersion()
}

// Apply replaces the identity headers with the set the official client sends to
// endpoint.
func (i Identity) Apply(headers http.Header, endpoint Endpoint) {
	if headers == nil || endpoint == EndpointOther || i.UserAgent == "" {
		return
	}
	for key := range headers {
		switch strings.ToLower(key) {
		case "user-agent", "originator", "version":
			delete(headers, key)
		}
	}
	headers.Set("User-Agent", i.UserAgent)
	if i.Originator != "" && endpoint != EndpointWham {
		headers.Set("Originator", i.Originator)
	}
	if i.Version != "" && (endpoint == EndpointCodex || endpoint == EndpointRealtime) {
		headers.Set("Version", i.Version)
	}
}

// IsCLI reports whether the identity is the command-line client.
func (i Identity) IsCLI() bool { return i.Originator == defaultOriginator }

// IsLinux reports whether the identity claims to run on Linux.
func (i Identity) IsLinux() bool {
	_, platform, _ := strings.Cut(i.UserAgent, " (")
	return platform != "" && !strings.HasPrefix(platform, "Mac OS") && !strings.HasPrefix(platform, "Windows")
}

func lockedUserAgent(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return strings.TrimSpace(cfg.CodexHeaderDefaults.UserAgent)
}

// officialClientVersion reports whether the pair names a supported official client.
// codex-tui is first-party too, but the CLI identity is the one we can match on the
// wire, so it is rewritten.
func officialClientVersion(userAgent, originator string) (string, bool) {
	product, version := parseUserAgent(userAgent)
	if version == "" || product != originator || !strings.HasPrefix(userAgent[len(product)+1+len(version):], " (") {
		return "", false
	}
	switch product {
	case defaultOriginator, "codex_vscode", "codex_atlas", "codex_chatgpt_desktop":
	default:
		if !strings.HasPrefix(product, "Codex ") {
			return "", false
		}
	}
	return version, compareVersions(version, minPassthroughVersion) >= 0
}

// parseUserAgent splits "{originator}/{version} ...". version is empty unless it is
// a full semantic version.
func parseUserAgent(userAgent string) (product, version string) {
	product, rest, found := strings.Cut(userAgent, "/")
	if !found {
		product, _, _ = strings.Cut(userAgent, " ")
		return product, ""
	}
	version, _, _ = strings.Cut(rest, " ")
	if _, ok := parseVersion(version); !ok {
		version = ""
	}
	return product, version
}

// parseVersion returns the numeric core of a semantic version.
func parseVersion(version string) ([3]int, bool) {
	var parsed [3]int
	core, suffix, hasSuffix := strings.Cut(version, "-")
	if hasSuffix && suffix == "" {
		return parsed, false
	}
	parts := strings.Split(core, ".")
	if len(parts) != len(parsed) {
		return parsed, false
	}
	for index, part := range parts {
		value, errParse := strconv.ParseUint(part, 10, 31)
		if errParse != nil {
			return parsed, false
		}
		parsed[index] = int(value)
	}
	return parsed, true
}

// compareVersions compares numeric cores. Invalid versions sort first.
func compareVersions(left, right string) int {
	a, _ := parseVersion(left)
	b, _ := parseVersion(right)
	for index := range a {
		if a[index] != b[index] {
			if a[index] < b[index] {
				return -1
			}
			return 1
		}
	}
	return 0
}
