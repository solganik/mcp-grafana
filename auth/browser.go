package auth

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

const (
	loginTimeout       = 5 * time.Minute
	cookiePollInterval = 500 * time.Millisecond
	grafanaSessionName = "grafana_session"
)

// BrowserLogin opens a real browser window to the Grafana login page and waits
// for the user to complete SSO authentication. Once authenticated, it captures
// the grafana_session cookie and returns it.
//
// A persistent Chrome profile is used so that IdP sessions (Okta, Google, etc.)
// are remembered. If the profile is locked by another Chrome instance, a
// temporary profile is used as fallback.
func BrowserLogin(grafanaURL string) (string, error) {
	parsedURL, err := url.Parse(grafanaURL)
	if err != nil {
		return "", fmt.Errorf("invalid Grafana URL: %w", err)
	}
	domain := parsedURL.Hostname()
	loginURL := strings.TrimRight(grafanaURL, "/") + "/login"

	sendNotification(
		"Grafana MCP - Login Required",
		"A browser window will open for Grafana SSO login. Please complete authentication.",
	)

	cookie, err := tryBrowserLogin(loginURL, domain, chromeProfileDir())
	if err != nil {
		slog.Warn("Browser login with persistent profile failed, retrying with temp profile", "error", err)
		cookie, err = tryBrowserLogin(loginURL, domain, "")
	}
	if err != nil {
		sendNotification(
			"Grafana MCP - Login Failed",
			fmt.Sprintf("Browser login timed out after %s. Please try again.", loginTimeout),
		)
		return "", fmt.Errorf("browser login failed: %w", err)
	}

	return cookie, nil
}

func tryBrowserLogin(loginURL, domain, profileDir string) (string, error) {
	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.Flag("headless", false),
		chromedp.Flag("disable-gpu", false),
		chromedp.WindowSize(1024, 768),
	)

	if profileDir != "" {
		if err := os.MkdirAll(profileDir, 0o700); err != nil {
			return "", fmt.Errorf("create chrome profile dir: %w", err)
		}
		removeStaleChromeLock(profileDir)
		opts = append(opts, chromedp.UserDataDir(profileDir))
		slog.Info("Starting browser login", "url", loginURL, "profile", profileDir)
	} else {
		slog.Info("Starting browser login with temporary profile", "url", loginURL)
	}

	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), opts...)
	defer allocCancel()

	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()

	timeoutCtx, timeoutCancel := context.WithTimeout(ctx, loginTimeout)
	defer timeoutCancel()

	var sessionCookie string
	apiUserURL := strings.TrimSuffix(loginURL, "/login") + "/api/user"

	err := chromedp.Run(timeoutCtx,
		chromedp.ActionFunc(func(ctx context.Context) error {
			// With a live IdP session /login redirects straight into SSO, which
			// Chrome reports as ERR_ABORTED for the original navigation. That is
			// progress, not failure: keep polling for the session cookie.
			if err := chromedp.Navigate(loginURL).Do(ctx); err != nil && !isNavigationAborted(err) {
				return err
			}
			return nil
		}),
		chromedp.ActionFunc(func(ctx context.Context) error {
			slog.Info("Browser opened, waiting for SSO login to complete...")
			for {
				select {
				case <-ctx.Done():
					return fmt.Errorf(
						"login timed out after %s — please complete SSO in the browser window that opened",
						loginTimeout,
					)
				default:
				}

				cookies, err := network.GetCookies().Do(ctx)
				if err != nil {
					return fmt.Errorf("failed to get cookies: %w", err)
				}

				for _, c := range cookies {
					if c.Name == grafanaSessionName && matchesDomain(c.Domain, domain) {
						// The login page and a persistent profile can both carry a
						// grafana_session cookie that is not authenticated. Accept it
						// only once the server confirms the session.
						if !sessionIsAuthenticated(ctx, apiUserURL) {
							continue
						}
						sessionCookie = c.Value
						slog.Info("Session cookie captured", "domain", c.Domain)
						return nil
					}
				}

				time.Sleep(cookiePollInterval)
			}
		}),
	)
	if err != nil {
		return "", err
	}

	if sessionCookie == "" {
		return "", fmt.Errorf("no grafana_session cookie found after login")
	}

	return sessionCookie, nil
}

func isNavigationAborted(err error) bool {
	return err != nil && strings.Contains(err.Error(), "net::ERR_ABORTED")
}

// sessionIsAuthenticated asks Grafana, from inside the browser that holds the
// session, whether the current cookies authenticate a user. Running the request
// in the page reuses the browser's own TLS trust and cookies.
func sessionIsAuthenticated(ctx context.Context, apiUserURL string) bool {
	var status int
	script := fmt.Sprintf(
		`fetch(%q, {credentials: "include"}).then(r => r.status).catch(() => 0)`,
		apiUserURL,
	)
	err := chromedp.Evaluate(script, &status, func(p *runtime.EvaluateParams) *runtime.EvaluateParams {
		return p.WithAwaitPromise(true)
	}).Do(ctx)
	if err != nil {
		return false
	}
	return status == 200
}

func chromeProfileDir() string {
	return filepath.Join(configDir(), "chrome-profile")
}

// removeStaleChromeLock removes a SingletonLock left behind by a previous
// Chrome process that didn't shut down cleanly. Without this, Chrome refuses
// to open a visible window with the profile, causing silent login failures.
func removeStaleChromeLock(profileDir string) {
	lockPath := filepath.Join(profileDir, "SingletonLock")
	target, err := os.Readlink(lockPath)
	if err != nil {
		return // no lock or not a symlink — nothing to do
	}
	// SingletonLock is a symlink to "hostname-pid". Check if the PID is still alive.
	if idx := strings.LastIndex(target, "-"); idx >= 0 {
		if pid, err := strconv.Atoi(target[idx+1:]); err == nil {
			if proc, err := os.FindProcess(pid); err == nil && proc.Signal(syscall.Signal(0)) == nil {
				slog.Debug("Chrome profile lock held by live process, not removing", "pid", pid)
				return
			}
		}
	}
	if err := os.Remove(lockPath); err != nil {
		slog.Warn("Failed to remove stale Chrome SingletonLock", "path", lockPath, "error", err)
		return
	}
	slog.Info("Removed stale Chrome SingletonLock", "path", lockPath, "target", target)
}

// matchesDomain checks if a cookie domain matches the target domain.
// Cookie domains may have a leading dot (e.g., ".jfrog.io").
func matchesDomain(cookieDomain, targetDomain string) bool {
	cookieDomain = strings.TrimPrefix(cookieDomain, ".")
	return strings.EqualFold(cookieDomain, targetDomain) ||
		strings.HasSuffix(targetDomain, "."+cookieDomain)
}
