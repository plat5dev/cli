// Package release finds the latest vX.Y.Z git tag on a plat5dev repo.
//
// Image workflows tag the repo. They do not publish a GitHub Release, so
// /releases/latest is not the pin.
package release

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var semverTag = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)

const (
	maxTagPages     = 10
	maxTagBodyBytes = 1 << 20
)

// Client talks to the GitHub API. Zero value uses api.github.com.
type Client struct {
	HTTP  *http.Client
	Base  string
	Token string
}

func (c Client) client() *http.Client {
	if c.HTTP != nil {
		cp := *c.HTTP
		if cp.CheckRedirect == nil {
			cp.CheckRedirect = noRedirects
		}
		return &cp
	}
	return &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: noRedirects,
	}
}

func noRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (c Client) base() string {
	if c.Base != "" {
		return strings.TrimRight(c.Base, "/")
	}
	return "https://api.github.com"
}

func (c Client) token() string {
	if t := strings.TrimSpace(c.Token); t != "" {
		return t
	}
	if t := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); t != "" {
		return t
	}
	return strings.TrimSpace(os.Getenv("GH_TOKEN"))
}

// Latest is the highest vX.Y.Z tag in repo ("owner/name").
func Latest(repo string) (string, error) {
	return Client{}.Latest(repo)
}

// Latest is the highest vX.Y.Z tag in repo ("owner/name").
func (c Client) Latest(repo string) (string, error) {
	if repo == "" || strings.Count(repo, "/") != 1 {
		return "", fmt.Errorf("release: repo must be owner/name, got %q", repo)
	}
	baseURL, err := url.Parse(c.base())
	if err != nil {
		return "", fmt.Errorf("release: invalid base URL: %w", err)
	}
	nextURL := c.base() + "/repos/" + repo + "/tags?per_page=100"
	var best string
	for page := 0; nextURL != "" && page < maxTagPages; page++ {
		names, next, err := c.tagPage(baseURL, nextURL)
		if err != nil {
			return "", fmt.Errorf("latest tag %s: %w", repo, err)
		}
		for _, name := range names {
			if !semverTag.MatchString(name) {
				continue
			}
			if best == "" || tagLess(best, name) {
				best = name
			}
		}
		nextURL = next
	}
	if nextURL != "" {
		return "", fmt.Errorf("latest tag %s: exceeded %d tag pages; specify an explicit version", repo, maxTagPages)
	}
	if best == "" {
		return "", fmt.Errorf("latest tag %s: no vX.Y.Z tag", repo)
	}
	return best, nil
}

func (c Client) tagPage(baseURL *url.URL, rawURL string) (names []string, next string, err error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, "", err
	}
	if !sameOrigin(baseURL, u) {
		return nil, "", fmt.Errorf("refusing cross-origin pagination link %q", rawURL)
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "plat5-cli")
	req.Header.Set("Accept", "application/vnd.github+json")
	if tok := c.token(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTagBodyBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > maxTagBodyBytes {
		return nil, "", fmt.Errorf("response body exceeded %d bytes", maxTagBodyBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var tags []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &tags); err != nil {
		return nil, "", err
	}
	names = make([]string, 0, len(tags))
	for _, t := range tags {
		names = append(names, t.Name)
	}
	next = nextLink(resp.Header.Get("Link"))
	if next != "" {
		nu, err := url.Parse(next)
		if err != nil || !sameOrigin(baseURL, nu) {
			return nil, "", fmt.Errorf("refusing cross-origin pagination link %q", next)
		}
	}
	return names, next, nil
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func nextLink(header string) string {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		start := strings.Index(part, "<")
		end := strings.Index(part, ">")
		if start >= 0 && end > start {
			return part[start+1 : end]
		}
	}
	return ""
}

// tagLess reports whether a is an older vX.Y.Z tag than b.
func tagLess(a, b string) bool {
	ap, aok := parseTag(a)
	bp, bok := parseTag(b)
	if !aok || !bok {
		return a < b
	}
	for i := 0; i < 3; i++ {
		if ap[i] != bp[i] {
			return ap[i] < bp[i]
		}
	}
	return false
}

func parseTag(s string) ([3]int, bool) {
	m := semverTag.FindStringSubmatch(s)
	if m == nil {
		return [3]int{}, false
	}
	var out [3]int
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}
