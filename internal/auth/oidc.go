package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/plat5dev/cli/internal/config"
)

const maxOIDCBodyBytes = 1 << 20 // 1 MiB

// DiscoveryDoc is the subset of OIDC Discovery (RFC 8414 / OpenID Connect Discovery 1.0)
// endpoints used by `plat5 login`.
type DiscoveryDoc struct {
	Issuer                      string `json:"issuer"`
	AuthorizationEndpoint       string `json:"authorization_endpoint"`
	TokenEndpoint               string `json:"token_endpoint"`
	DeviceAuthorizationEndpoint string `json:"device_authorization_endpoint"`
	JWKSURI                     string `json:"jwks_uri"`
}

func noRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func safeHTTPClient(client *http.Client, timeout time.Duration) *http.Client {
	if client == nil {
		return &http.Client{Timeout: timeout, CheckRedirect: noRedirects}
	}
	cp := *client
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = noRedirects
	}
	return &cp
}

// validateOIDCEndpoint enforces HTTPS for remote OIDC endpoints, permitting
// plain HTTP only for loopback addresses (localhost / 127.0.0.0/8 / ::1).
func validateOIDCEndpoint(name, raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("%s is empty", name)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid %s URL %q", name, raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if config.IsLoopbackURL(raw) {
			return nil
		}
		return fmt.Errorf("%s %q must use https (http is allowed only for loopback)", name, raw)
	default:
		return fmt.Errorf("%s %q has unsupported scheme %q", name, raw, u.Scheme)
	}
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeded %d bytes", limit)
	}
	return data, nil
}

// Discover fetches {issuer}/.well-known/openid-configuration and verifies
// RFC 8414 §3.3 issuer equality and endpoint schemes.
func Discover(ctx context.Context, client *http.Client, issuer string) (*DiscoveryDoc, error) {
	if err := validateOIDCEndpoint("issuer", issuer); err != nil {
		return nil, err
	}
	httpClient := safeHTTPClient(client, 15*time.Second)
	u := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery %s: %w", u, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := readBoundedBody(resp.Body, maxOIDCBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("read oidc discovery %s: %w", u, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc discovery %s: HTTP %d", u, resp.StatusCode)
	}
	var doc DiscoveryDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode oidc discovery %s: %w", u, err)
	}
	if doc.Issuer != issuer {
		return nil, fmt.Errorf("oidc discovery issuer mismatch: expected %q, got %q", issuer, doc.Issuer)
	}
	for name, ep := range map[string]string{
		"authorization_endpoint":        doc.AuthorizationEndpoint,
		"token_endpoint":                doc.TokenEndpoint,
		"device_authorization_endpoint": doc.DeviceAuthorizationEndpoint,
	} {
		if ep != "" {
			if err := validateOIDCEndpoint(name, ep); err != nil {
				return nil, err
			}
		}
	}
	return &doc, nil
}

// LoginParams configures an OAuth 2.0 login flow (PKCE or Device Flow).
type LoginParams struct {
	Issuer                      string
	IssuerName                  string
	ClientID                    string
	Audience                    string
	Scopes                      []string
	TokenSource                 string // "access_token" or "id_token"
	AuthorizationEndpoint       string
	TokenEndpoint               string
	DeviceAuthorizationEndpoint string
	NoBrowser                   bool
	HTTPClient                  *http.Client
	Out                         io.Writer
	// OpenBrowser overrides browser launching (used in tests).
	OpenBrowser func(string) error
}

func randomURLSafe(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func pkceS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func resolveEndpoints(ctx context.Context, p *LoginParams) (authz, token, device string, err error) {
	authz = strings.TrimSpace(p.AuthorizationEndpoint)
	token = strings.TrimSpace(p.TokenEndpoint)
	device = strings.TrimSpace(p.DeviceAuthorizationEndpoint)
	if authz != "" && token != "" && device != "" {
		return authz, token, device, validateResolvedEndpoints(authz, token, device)
	}
	doc, derr := Discover(ctx, p.HTTPClient, p.Issuer)
	if derr != nil {
		if token != "" && (authz != "" || device != "") {
			return authz, token, device, validateResolvedEndpoints(authz, token, device)
		}
		return "", "", "", derr
	}
	if authz == "" {
		authz = doc.AuthorizationEndpoint
	}
	if token == "" {
		token = doc.TokenEndpoint
	}
	if device == "" {
		device = doc.DeviceAuthorizationEndpoint
	}
	return authz, token, device, validateResolvedEndpoints(authz, token, device)
}

func validateResolvedEndpoints(authz, token, device string) error {
	for name, ep := range map[string]string{
		"authorization_endpoint":        authz,
		"token_endpoint":                token,
		"device_authorization_endpoint": device,
	} {
		if ep != "" {
			if err := validateOIDCEndpoint(name, ep); err != nil {
				return err
			}
		}
	}
	return nil
}

func scopesOrDefault(scopes []string) []string {
	if len(scopes) == 0 {
		return []string{"openid"}
	}
	return scopes
}

type deviceAuthResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int64  `json:"expires_in"`
	Interval                int64  `json:"interval"`
	Error                   string `json:"error"`
	ErrorDescription        string `json:"error_description"`
}

// LoginDeviceCode runs RFC 8628 OAuth 2.0 Device Authorization Grant for headless/SSH terminals.
func LoginDeviceCode(ctx context.Context, p LoginParams) (*StoredCredential, error) {
	client := safeHTTPClient(p.HTTPClient, 30*time.Second)
	_, tokenEndpoint, deviceEndpoint, err := resolveEndpoints(ctx, &p)
	if err != nil {
		return nil, err
	}
	if deviceEndpoint == "" || tokenEndpoint == "" {
		return nil, fmt.Errorf("issuer %q does not advertise device_authorization_endpoint and token_endpoint", p.Issuer)
	}

	scopes := scopesOrDefault(p.Scopes)
	form := url.Values{
		"client_id": {p.ClientID},
		"scope":     {strings.Join(scopes, " ")},
	}
	if p.Audience != "" {
		form.Set("audience", p.Audience)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, deviceEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("device authorization request: %w", err)
	}
	body, readErr := readBoundedBody(resp.Body, maxOIDCBodyBytes)
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read device authorization response: %w", readErr)
	}

	var dev deviceAuthResponse
	if err := json.Unmarshal(body, &dev); err != nil {
		return nil, fmt.Errorf("decode device authorization response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode >= 400 || dev.Error != "" {
		return nil, fmt.Errorf("device authorization failed (%s): %s", dev.Error, dev.ErrorDescription)
	}
	if dev.DeviceCode == "" || dev.VerificationURI == "" {
		return nil, errors.New("incomplete device authorization response from IdP")
	}
	if err := validateOIDCEndpoint("verification_uri", dev.VerificationURI); err != nil {
		return nil, err
	}
	if dev.VerificationURIComplete != "" {
		if err := validateOIDCEndpoint("verification_uri_complete", dev.VerificationURIComplete); err != nil {
			return nil, err
		}
	}

	out := p.Out
	if out == nil {
		out = os.Stdout
	}
	if dev.VerificationURIComplete != "" {
		_, _ = fmt.Fprintf(out, "Visit this URL to sign in:\n  %s\n(code: %s)\n", dev.VerificationURIComplete, dev.UserCode)
	} else {
		_, _ = fmt.Fprintf(out, "Visit %s and enter code: %s\n", dev.VerificationURI, dev.UserCode)
	}

	interval := time.Duration(dev.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(dev.ExpiresIn) * time.Second)
	if dev.ExpiresIn <= 0 {
		deadline = time.Now().Add(10 * time.Minute)
	}

	for {
		if time.Now().After(deadline) {
			return nil, errors.New("device code expired before authorization completed")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}

		pollForm := url.Values{
			"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
			"client_id":   {p.ClientID},
			"device_code": {dev.DeviceCode},
		}
		tok, pollErr := pollDeviceToken(ctx, client, tokenEndpoint, pollForm)
		if pollErr != nil {
			switch pollErr.code {
			case "authorization_pending":
				continue
			case "slow_down":
				interval += 5 * time.Second
				continue
			default:
				return nil, fmt.Errorf("device login failed (%s): %s", pollErr.code, pollErr.desc)
			}
		}
		return buildStoredCredential(p, tokenEndpoint, scopes, tok, time.Now()), nil
	}
}
