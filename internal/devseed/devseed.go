// Package devseed gives a fresh local stack something to call with: the dev
// person, their name, a node named Dev of each root kind, and a personal
// key, which reaches every tree its person can. It goes through identity's
// routes at the gateway like any client, with a token from local Auth's dev
// mode. Nothing here reaches past the gateway.
package devseed

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/plat5dev/cli/internal/state"
)

const (
	maxDevSeedBodyBytes = 4 << 20 // 4 MiB
	maxNodePages        = 100
)

// RootKind is a root kind of the config and its collection at the gateway:
// orgs, for /orgs/{organization}.
type RootKind struct {
	Kind       string
	Collection string
}

// Client reaches the local stack.
type Client struct {
	GatewayURL string
	AuthURL    string
	ClientID   string
	Email      string
	Name       string
	NodeName   string
	Roots      []RootKind
	HTTP       *http.Client
	Warn       func(string)
}

func (c Client) warn(msg string) {
	if c.Warn != nil {
		c.Warn(msg)
	}
}

func noRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (c Client) http() *http.Client {
	if c.HTTP != nil {
		cp := *c.HTTP
		if cp.CheckRedirect == nil {
			cp.CheckRedirect = noRedirects
		}
		return &cp
	}
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirects}
}

// Ensure returns working dev data: prev's while its key still works (ensuring
// any newly configured roots too), else re-seeds on 401.
func Ensure(c Client, prev *state.Dev) (*state.Dev, error) {
	if prev != nil && prev.Email == c.Email && prev.Key != "" {
		u, err := c.checkKey(prev.Key)
		if err == nil {
			if err := c.ensureName(prev.Key, u); err != nil {
				return nil, err
			}
			dev := &state.Dev{
				Email:  prev.Email,
				UserID: u.ID,
				Key:    prev.Key,
			}
			for _, root := range c.Roots {
				n, err := c.ensureRoot(prev.Key, root)
				if err != nil {
					return nil, err
				}
				dev.Nodes = append(dev.Nodes, n)
			}
			return dev, nil
		}
		// Only fall through to re-seed when the previous key is unauthorized (DB reset/revoked).
		if !isStatus(err, http.StatusUnauthorized) {
			return nil, err
		}
	}
	token, err := c.devToken()
	if err != nil {
		return nil, err
	}
	var u user
	if err := c.call("GET", "/user", token, nil, &u); err != nil {
		return nil, err
	}
	if err := c.ensureName(token, u); err != nil {
		return nil, err
	}
	dev := &state.Dev{Email: c.Email, UserID: u.ID}
	for _, root := range c.Roots {
		n, err := c.ensureRoot(token, root)
		if err != nil {
			return nil, err
		}
		dev.Nodes = append(dev.Nodes, n)
	}
	var key struct {
		Key string `json:"key"`
	}
	if err := c.call("POST", "/user/keys", token, map[string]string{"name": keyName}, &key); err != nil {
		return nil, err
	}
	dev.Key = key.Key
	return dev, nil
}

const keyName = "plat5 dev"

// user is GET /user's answer: name is null until it's set.
type user struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
}

func (c Client) checkKey(key string) (user, error) {
	var u user
	if err := c.call("GET", "/user", key, nil, &u); err != nil {
		return user{}, err
	}
	return u, nil
}

// ensureName names the dev person with credential, a token or their key, while
// they have no name. A name already set, by the seed or by the person, stays.
func (c Client) ensureName(credential string, u user) error {
	if u.Name != nil || c.Name == "" {
		return nil
	}
	err := c.call("PATCH", "/user", credential, map[string]string{"name": c.Name}, nil)
	if IsNotFound(err) {
		c.warn("the dev person has no name: the config has no PATCH /user")
		return nil
	}
	return err
}

type node struct {
	ID          string  `json:"id"`
	Slug        *string `json:"slug"`
	DisplayName string  `json:"display_name"`
	ParentID    *string `json:"parent_id"`
}

// ensureRoot is the dev person's root of this kind named NodeName, made on
// first use.
func (c Client) ensureRoot(token string, root RootKind) (state.DevNode, error) {
	list := "/user/nodes?kind=" + url.QueryEscape(root.Kind)
	path := list
	for pageNum := 0; pageNum < maxNodePages; pageNum++ {
		var page struct {
			Nodes   []node `json:"nodes"`
			HasMore bool   `json:"has_more"`
		}
		if err := c.call("GET", path, token, nil, &page); err != nil {
			return state.DevNode{}, err
		}
		for _, n := range page.Nodes {
			if n.ParentID == nil && n.DisplayName == c.NodeName {
				return root.devNode(n), nil
			}
		}
		if !page.HasMore || len(page.Nodes) == 0 {
			break
		}
		path = list + "&starting_after=" + url.QueryEscape(page.Nodes[len(page.Nodes)-1].ID)
		if pageNum == maxNodePages-1 {
			return state.DevNode{}, fmt.Errorf("listing %s nodes exceeded %d pages", root.Kind, maxNodePages)
		}
	}
	var n node
	if err := c.call("POST", "/"+root.Collection, token, map[string]string{"display_name": c.NodeName}, &n); err != nil {
		return state.DevNode{}, err
	}
	return root.devNode(n), nil
}

func (r RootKind) devNode(n node) state.DevNode {
	slug := ""
	if n.Slug != nil {
		slug = *n.Slug
	}
	segment := slug
	if segment == "" {
		segment = n.ID
	}
	return state.DevNode{Kind: r.Kind, ID: n.ID, Slug: slug, Path: "/" + r.Collection + "/" + segment}
}

func (c Client) devToken() (string, error) {
	body, _ := json.Marshal(map[string]string{"email": c.Email, "client_id": c.ClientID})
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(c.AuthURL, "/")+"/dev/token", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http().Do(req)
	if err != nil {
		return "", fmt.Errorf("dev token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDevSeedBodyBytes+1))
	if err != nil {
		return "", fmt.Errorf("dev token: read response: %w", err)
	}
	if len(data) > maxDevSeedBodyBytes {
		return "", fmt.Errorf("dev token: response exceeded %d bytes", maxDevSeedBodyBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("dev token: %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("dev token: no access_token in response")
	}
	return out.AccessToken, nil
}

// call sends one request to the gateway with credential, a token or a key, as
// Authorization: Bearer.
func (c Client) call(method, path, credential string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, strings.TrimRight(c.GatewayURL, "/")+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+credential)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDevSeedBodyBytes+1))
	if err != nil {
		return fmt.Errorf("%s %s: read response: %w", method, path, err)
	}
	if len(data) > maxDevSeedBodyBytes {
		return fmt.Errorf("%s %s: response exceeded %d bytes", method, path, maxDevSeedBodyBytes)
	}
	if resp.StatusCode/100 != 2 {
		return statusError{resp.StatusCode, fmt.Sprintf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(data)))}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%s %s: %w", method, path, err)
		}
	}
	return nil
}

// statusError is a gateway answer that was not 2xx.
type statusError struct {
	code int
	msg  string
}

func (e statusError) Error() string { return e.msg }

func isStatus(err error, code int) bool {
	var se statusError
	return errors.As(err, &se) && se.code == code
}

// IsNotFound is the gateway's answer for a route the config leaves out.
func IsNotFound(err error) bool { return isStatus(err, http.StatusNotFound) }
