package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	IDToken          string `json:"id_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

type oauthPollError struct {
	code string
	desc string
}

// RefreshToken refreshes an expired StoredCredential using its OAuth refresh_token.
func RefreshToken(ctx context.Context, client *http.Client, cred *StoredCredential) (*StoredCredential, error) {
	if cred == nil || cred.RefreshToken == "" || cred.TokenEndpoint == "" || cred.ClientID == "" {
		return nil, errors.New("credential cannot be refreshed; run `plat5 login`")
	}
	if err := validateOIDCEndpoint("token_endpoint", cred.TokenEndpoint); err != nil {
		return nil, err
	}
	httpClient := safeHTTPClient(client, 15*time.Second)
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {cred.ClientID},
		"refresh_token": {cred.RefreshToken},
	}
	tok, err := postTokenForm(ctx, httpClient, cred.TokenEndpoint, form)
	if err != nil {
		return nil, err
	}
	updated := *cred
	if tok.AccessToken != "" {
		updated.AccessToken = tok.AccessToken
	}
	if tok.IDToken != "" {
		updated.IDToken = tok.IDToken
	}
	if tok.RefreshToken != "" {
		updated.RefreshToken = tok.RefreshToken
	}
	updated.ExpiresAt = resolveExpiry(&updated, tok.ExpiresIn, time.Now())
	return &updated, nil
}

func pollDeviceToken(ctx context.Context, client *http.Client, endpoint string, form url.Values) (*tokenResponse, *oauthPollError) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, &oauthPollError{code: "request_error", desc: err.Error()}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return nil, &oauthPollError{code: "network_error", desc: err.Error()}
	}
	body, readErr := readBoundedBody(resp.Body, maxOIDCBodyBytes)
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, &oauthPollError{code: "read_error", desc: readErr.Error()}
	}
	var tok tokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, &oauthPollError{code: "decode_error", desc: err.Error()}
	}
	if resp.StatusCode >= 400 || tok.Error != "" {
		code := tok.Error
		if code == "" {
			code = fmt.Sprintf("http_%d", resp.StatusCode)
		}
		return nil, &oauthPollError{code: code, desc: tok.ErrorDescription}
	}
	return &tok, nil
}

func postTokenForm(ctx context.Context, client *http.Client, endpoint string, form url.Values) (*tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token exchange %s: %w", endpoint, err)
	}
	body, readErr := readBoundedBody(resp.Body, maxOIDCBodyBytes)
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read token response: %w", readErr)
	}
	var tok tokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("decode token response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode >= 400 || tok.Error != "" {
		return nil, fmt.Errorf("token exchange failed (%s): %s", tok.Error, tok.ErrorDescription)
	}
	if tok.AccessToken == "" && tok.IDToken == "" {
		return nil, errors.New("token response contained neither access_token nor id_token")
	}
	return &tok, nil
}

func buildStoredCredential(p LoginParams, tokenEndpoint string, scopes []string, tok *tokenResponse, now time.Time) *StoredCredential {
	ts := p.TokenSource
	if ts == "" {
		ts = "access_token"
	}
	cred := &StoredCredential{
		Issuer:        p.Issuer,
		IssuerName:    p.IssuerName,
		ClientID:      p.ClientID,
		Audience:      p.Audience,
		Scopes:        scopes,
		TokenSource:   ts,
		TokenEndpoint: tokenEndpoint,
		AccessToken:   tok.AccessToken,
		IDToken:       tok.IDToken,
		RefreshToken:  tok.RefreshToken,
	}
	cred.ExpiresAt = resolveExpiry(cred, tok.ExpiresIn, now)
	return cred
}

// resolveExpiry computes ExpiresAt for the active token: for id_token flows
// (or when expires_in is absent), it parses the JWT exp claim directly so
// id_token expiry does not drift from access_token expires_in.
func resolveExpiry(cred *StoredCredential, expiresIn int64, now time.Time) time.Time {
	if cred.TokenSource == "id_token" && cred.IDToken != "" {
		if exp, ok := parseJWTExp(cred.IDToken); ok {
			return exp
		}
	}
	if expiresIn > 0 {
		return now.UTC().Add(time.Duration(expiresIn) * time.Second)
	}
	if active := cred.ActiveToken(); active != "" {
		if exp, ok := parseJWTExp(active); ok {
			return exp
		}
	}
	return cred.ExpiresAt
}

func parseJWTExp(raw string) (time.Time, bool) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0).UTC(), true
}

// ReadTokenFile reads a bearer token from a file (e.g. Kubernetes projected ServiceAccount token).
func ReadTokenFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read token file %s: %w", path, err)
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", fmt.Errorf("token file %s is empty", path)
	}
	return tok, nil
}

// ExecTokenCmd runs an external credential helper command and returns its trimmed stdout.
func ExecTokenCmd(ctx context.Context, command string) (string, error) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", command)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", command)
	}
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("token command failed: %s", strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("token command failed: %w", err)
	}
	tok := strings.TrimSpace(string(out))
	if tok == "" {
		return "", errors.New("token command produced empty output")
	}
	return tok, nil
}

// FetchGitHubOIDC requests a short-lived workload OIDC JWT from GitHub Actions'
// standard ACTIONS_ID_TOKEN_REQUEST_URL endpoint.
func FetchGitHubOIDC(ctx context.Context, client *http.Client, audience string) (string, error) {
	reqURL := strings.TrimSpace(os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"))
	reqTok := strings.TrimSpace(os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN"))
	if reqURL == "" || reqTok == "" {
		return "", nil
	}
	if err := validateOIDCEndpoint("ACTIONS_ID_TOKEN_REQUEST_URL", reqURL); err != nil {
		return "", err
	}
	httpClient := safeHTTPClient(client, 15*time.Second)
	u, err := url.Parse(reqURL)
	if err != nil {
		return "", fmt.Errorf("invalid ACTIONS_ID_TOKEN_REQUEST_URL: %w", err)
	}
	if audience != "" {
		q := u.Query()
		q.Set("audience", audience)
		u.RawQuery = q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+reqTok)
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch GitHub Actions OIDC token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := readBoundedBody(resp.Body, maxOIDCBodyBytes)
	if err != nil {
		return "", fmt.Errorf("read GitHub Actions OIDC response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch GitHub Actions OIDC token: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Value == "" {
		return "", errors.New("GitHub Actions OIDC response missing token value")
	}
	return out.Value, nil
}

// GitLabOIDCToken returns the standard GitLab CI id_tokens export if set.
func GitLabOIDCToken() string {
	return strings.TrimSpace(os.Getenv("PLAT5_OIDC_TOKEN"))
}
