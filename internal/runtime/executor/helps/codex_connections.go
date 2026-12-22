package helps

import (
	"context"
	"net/http"
	"strings"
	"time"

	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codextls"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	// codexPoolDefaultIdleTimeout is the pool idle timeout of the official client's
	// HTTP library.
	codexPoolDefaultIdleTimeout = 90 * time.Second
	// codexPoolMaxIdleTimeout matches the read deadline of an unused WebSocket.
	codexPoolMaxIdleTimeout = 300 * time.Second
	codexPoolDefaultMaxIdle = 2
	codexPoolMaxIdle        = 100

	codexCookieStoreCapacity = 1024
)

// CodexPoolSettings is the resolved upstream.codex.connection-pool block.
type CodexPoolSettings struct {
	// Enabled reports whether cookies and, with a positive MaxIdle, connections are kept.
	Enabled bool
	// IdleTimeout bounds how long a connection may stay unused.
	IdleTimeout time.Duration
	// MaxIdle is the number of idle HTTP connections kept per account. Zero keeps none.
	MaxIdle int
}

// ResolveCodexPoolSettings applies the defaults and bounds of upstream.codex.connection-pool.
func ResolveCodexPoolSettings(cfg *config.Config) CodexPoolSettings {
	if cfg == nil || cfg.Codex.ConnectionPool.Enabled == nil || !*cfg.Codex.ConnectionPool.Enabled {
		return CodexPoolSettings{}
	}
	pool := cfg.Codex.ConnectionPool
	settings := CodexPoolSettings{Enabled: true, IdleTimeout: codexPoolDefaultIdleTimeout, MaxIdle: codexPoolDefaultMaxIdle}
	if raw := strings.TrimSpace(pool.IdleConnTimeout); raw != "" {
		idle, errParse := time.ParseDuration(raw)
		switch {
		case errParse != nil:
			log.Warnf("codex connection pool: invalid idle-conn-timeout %q, using %s", raw, codexPoolDefaultIdleTimeout)
		case idle <= 0:
			settings.MaxIdle = 0
		default:
			settings.IdleTimeout = min(idle, codexPoolMaxIdleTimeout)
		}
	}
	if pool.MaxIdleConnsPerHost != nil && settings.MaxIdle > 0 {
		settings.MaxIdle = min(max(*pool.MaxIdleConnsPerHost, 0), codexPoolMaxIdle)
	}
	return settings
}

type codexCookieKey struct {
	account string
	proxy   string
}

var codexCookieStores = internalcache.NewBoundedLRU[codexCookieKey, *codextls.CookieStore](codexCookieStoreCapacity, nil)

// CodexCookies returns the edge-cookie store for the account and the proxy that a
// request with ctx uses. It returns nil, which stores nothing, unless
// upstream.codex.connection-pool is enabled and the account is identifiable.
func CodexCookies(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) *codextls.CookieStore {
	if !ResolveCodexPoolSettings(cfg).Enabled {
		return nil
	}
	// The access token rotates while the account stays the same, so it is not part of the key.
	account := proxyPoolIdentity(auth)
	if account == "" {
		return nil
	}
	setting, errParse := proxyutil.Parse(effectiveProxyURL(ctx, cfg, auth))
	if errParse != nil {
		return nil
	}
	proxyKey, _ := proxyPoolCacheTarget(setting)
	return codexCookieStores.GetOrAdd(codexCookieKey{account: account, proxy: proxyKey}, codextls.NewCookieStore)
}

// pooledCodexTransport returns the account's keep-alive transport for proxyURL, or nil
// when upstream.codex.connection-pool keeps no connections for this request.
func pooledCodexTransport(proxyURL string, cfg *config.Config, auth *cliproxyauth.Auth) http.RoundTripper {
	settings := ResolveCodexPoolSettings(cfg)
	if settings.MaxIdle <= 0 || proxyPoolScope(auth) == proxyPoolAnonymousScope {
		return nil
	}
	transport, _ := pooledTransportWithSettings(proxyPoolKindCodex, proxyURL, config.ProxyConnectionPoolConfig{
		IdleConnTimeout:     settings.IdleTimeout.String(),
		MaxIdleConnsPerHost: &settings.MaxIdle,
	}, cfg, auth, func() (*http.Transport, error) {
		return codextls.NewHTTPTransport(CodexTLSOptions(proxyURL)), nil
	})
	if transport == nil {
		return nil
	}
	return &codexKeepAliveTransport{base: transport}
}

// CloseCodexAuthConnections drops everything kept for a removed account: edge cookies,
// idle connections, and its WebSocket fallback state. Connections in use close when their
// request ends.
func CloseCodexAuthConnections(authID string) {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return
	}
	account := proxyPoolIDPrefix + authID
	codexCookieStores.DeleteMatching(func(key codexCookieKey) bool { return key.account == account })
	forgetCodexWebsocketFailure(account)
	codexSockets.setOwner(account, "")
	closeCodexTransports(account, "")
}

// SyncCodexAuthConnections closes the idle connections that a changed account may not use
// any more: all of them once it is disabled, otherwise those opened with an earlier
// credential or proxy.
func SyncCodexAuthConnections(auth *cliproxyauth.Auth) {
	account := proxyPoolIdentity(auth)
	if account == "" {
		return
	}
	if auth.Disabled || auth.Status == cliproxyauth.StatusDisabled {
		CloseCodexAuthConnections(auth.ID)
		return
	}
	codexSockets.setOwner(account, codexConnectionOwner(auth))
	closeCodexTransports(account, proxyPoolScope(auth))
}

// closeCodexTransports closes the account's idle HTTP connections except those of the
// credential named by keepScope.
func closeCodexTransports(account, keepScope string) {
	proxyTransportCache.CloseMatching(func(key proxyPoolKey) bool {
		return key.kind == proxyPoolKindCodex && key.scope != keepScope &&
			(key.scope == account || strings.HasPrefix(key.scope, account+"#"))
	})
}
