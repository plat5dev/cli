package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// LoginPKCE runs RFC 8252 Authorization Code + PKCE (RFC 7636 S256) with a
// hardened ephemeral loopback callback listener.
func LoginPKCE(ctx context.Context, p LoginParams) (*StoredCredential, error) {
	client := safeHTTPClient(p.HTTPClient, 30*time.Second)
	authzEndpoint, tokenEndpoint, _, err := resolveEndpoints(ctx, &p)
	if err != nil {
		return nil, err
	}
	if authzEndpoint == "" || tokenEndpoint == "" {
		return nil, fmt.Errorf("issuer %q does not advertise authorization_endpoint and token_endpoint", p.Issuer)
	}

	verifier, err := randomURLSafe(32)
	if err != nil {
		return nil, err
	}
	state, err := randomURLSafe(16)
	if err != nil {
		return nil, err
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen loopback callback: %w", err)
	}
	defer func() { _ = ln.Close() }()
	redirectURI := fmt.Sprintf("http://%s/callback", ln.Addr().String())

	type callbackResult struct {
		code string
		err  error
	}
	resultCh := make(chan callbackResult, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		gotState := q.Get("state")
		if len(gotState) != len(state) || subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			// Ignore bad-state probes rather than aborting the user's in-flight login.
			http.Error(w, "state mismatch", http.StatusBadRequest)
			return
		}
		if e := q.Get("error"); e != "" {
			desc := q.Get("error_description")
			http.Error(w, "authentication failed", http.StatusBadRequest)
			select {
			case resultCh <- callbackResult{err: fmt.Errorf("oauth error %s: %s", e, desc)}:
			default:
			}
			return
		}
		code := q.Get("code")
		if code == "" {
			http.Error(w, "missing authorization code", http.StatusBadRequest)
			select {
			case resultCh <- callbackResult{err: errors.New("missing authorization code")}:
			default:
			}
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, "<!doctype html><html><body><h2>Signed in to Plat5.</h2><p>You can close this tab and return to your terminal.</p></body></html>")
		select {
		case resultCh <- callbackResult{code: code}:
		default:
		}
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	scopes := scopesOrDefault(p.Scopes)
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {p.ClientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {strings.Join(scopes, " ")},
		"state":                 {state},
		"code_challenge":        {pkceS256(verifier)},
		"code_challenge_method": {"S256"},
	}
	if p.Audience != "" {
		q.Set("audience", p.Audience)
	}
	sep := "?"
	if strings.Contains(authzEndpoint, "?") {
		sep = "&"
	}
	authURL := authzEndpoint + sep + q.Encode()

	out := p.Out
	if out == nil {
		out = os.Stdout
	}
	if !p.NoBrowser {
		opener := p.OpenBrowser
		if opener == nil {
			opener = openBrowser
		}
		if err := opener(authURL); err != nil {
			_, _ = fmt.Fprintf(out, "Open this URL in your browser to sign in:\n  %s\n", authURL)
		} else {
			_, _ = fmt.Fprintf(out, "Opening browser to sign in...\nIf it didn't open, visit:\n  %s\n", authURL)
		}
	} else {
		_, _ = fmt.Fprintf(out, "Open this URL in your browser to sign in:\n  %s\n", authURL)
	}

	var code string
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-resultCh:
		if res.err != nil {
			return nil, res.err
		}
		code = res.code
	}

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {p.ClientID},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	}
	tok, err := postTokenForm(ctx, client, tokenEndpoint, form)
	if err != nil {
		return nil, err
	}
	return buildStoredCredential(p, tokenEndpoint, scopes, tok, time.Now()), nil
}
