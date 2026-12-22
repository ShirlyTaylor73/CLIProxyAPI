package codexidentity

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	// versionFloor is the release the TLS and header samples were captured from.
	// Capture them again before raising it.
	versionFloor           = "0.179.0"
	versionRefreshInterval = 6 * time.Hour
	releaseTagPrefix       = "rust-v"
	maxReleaseBodyBytes    = 4 << 20
)

var (
	latestReleaseURL = "https://api.github.com/repos/openai/codex/releases/latest"
	latestVersion    atomic.Pointer[string]
)

// LatestVersion returns the newest known official release, never below the built-in floor.
func LatestVersion() string {
	if version := latestVersion.Load(); version != nil {
		return *version
	}
	return versionFloor
}

// StartVersionUpdater refreshes the official client version in the background until
// ctx ends. currentConfig is read on every refresh so hot reloads apply.
func StartVersionUpdater(ctx context.Context, currentConfig func() *config.Config) {
	go func() {
		ticker := time.NewTicker(versionRefreshInterval)
		defer ticker.Stop()
		for {
			if errRefresh := refreshVersion(ctx, currentConfig()); errRefresh != nil && ctx.Err() == nil {
				log.WithError(errRefresh).Warnf("failed to refresh the codex client version, keeping %s", LatestVersion())
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

func refreshVersion(ctx context.Context, cfg *config.Config) error {
	if lockedUserAgent(cfg) != "" {
		return nil
	}
	proxyURL := ""
	if cfg != nil {
		proxyURL = strings.TrimSpace(cfg.ProxyURL)
	}
	version, errFetch := fetchLatestVersion(ctx, proxyURL)
	if errFetch != nil {
		return errFetch
	}
	if compareVersions(version, LatestVersion()) > 0 {
		latestVersion.Store(&version)
		log.Infof("codex client version updated to %s", version)
	}
	return nil
}

func fetchLatestVersion(ctx context.Context, proxyURL string) (_ string, err error) {
	client := &http.Client{}
	if proxyURL != "" {
		transport, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
		if errBuild != nil {
			return "", proxyutil.NewConfigError(proxyURL, errBuild)
		}
		client.Transport = transport
		defer transport.CloseIdleConnections()
	}
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, latestReleaseURL, nil)
	if errRequest != nil {
		return "", errRequest
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "CLIProxyAPI")
	resp, errDo := client.Do(req)
	if errDo != nil {
		return "", errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil && err == nil {
			err = fmt.Errorf("close release response: %w", errClose)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("release request returned status %d", resp.StatusCode)
	}
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, maxReleaseBodyBytes))
	if errRead != nil {
		return "", errRead
	}
	release := ojson.ParseBytes(body)
	tag := release.Get("tag_name").String()
	version, isRelease := strings.CutPrefix(tag, releaseTagPrefix)
	_, valid := parseVersion(version)
	if !isRelease || !valid || strings.Contains(version, "-") || release.Get("prerelease").Bool() || release.Get("draft").Bool() {
		return "", fmt.Errorf("release tag %q is not a stable codex release", tag)
	}
	return version, nil
}
