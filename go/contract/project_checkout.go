package contract

import (
	"net/url"
	"strings"
)

// ValidCheckoutRemote accepts the same repository identities as publishing,
// with no credential embedded in the URL passed to the host.
func ValidCheckoutRemote(repo ProjectRepo) bool {
	if repo.Remote == nil {
		return false
	}
	var forge, host string
	if repo.Forge != nil {
		forge = *repo.Forge
	}
	if repo.Host != nil {
		host = *repo.Host
	}
	remote := *repo.Remote
	if remote != strings.TrimSpace(remote) {
		return false
	}
	if _, ok := ParseRepoRemote(remote, forge, host); !ok {
		return false
	}
	if strings.HasPrefix(remote, "ssh://") {
		u, err := url.Parse(remote)
		if err != nil {
			return false
		}
		if _, password := u.User.Password(); password {
			return false
		}
	}
	return true
}
