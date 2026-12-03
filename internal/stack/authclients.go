package stack

import (
	"encoding/json"
	"fmt"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/fsutil"
)

// AuthClientEntry matches github.com/plat5dev/auth/config.OAuthClientConfig
// for AUTH_CLIENTS_FILE (C4-1).
type AuthClientEntry struct {
	ID           string   `json:"id"`
	RedirectURIs []string `json:"redirect_uris"`
	Audiences    []string `json:"audiences"`
}

// BuildAuthClients constructs the AUTH_CLIENTS_FILE payload for local Plat5 Auth
// when multiple auth.clients are configured (C4-1).
func BuildAuthClients(c config.Resolved) []AuthClientEntry {
	redirects := c.AuthRedirectURIs()
	if redirects == nil {
		redirects = []string{}
	}
	clients := c.AuthClients()
	entries := make([]AuthClientEntry, 0, len(clients))
	for _, id := range clients {
		entries = append(entries, AuthClientEntry{
			ID:           id,
			RedirectURIs: append([]string{}, redirects...),
			Audiences:    []string{id},
		})
	}
	return entries
}

func writeAuthClientsFile(path string, c config.Resolved) error {
	entries := BuildAuthClients(c)
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal auth-clients.json: %w", err)
	}
	data = append(data, '\n')
	return fsutil.WriteFileAtomic(path, data, 0o600)
}
