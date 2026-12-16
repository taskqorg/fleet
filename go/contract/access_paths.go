package contract

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

// ChrootPath is the one owner of which paths a files grant serves (the gateway and dispatch's host-path check call it). It maps a path the agent gives (a server path under a granted folder, or /<folder>/... inside the grant's
// chroot) to the chroot path; anything else is refused.
func ChrootPath(granted []string, given string) (string, error) {
	for _, part := range strings.Split(given, "/") {
		if part == ".." {
			return "", errors.New("path may not contain ..")
		}
	}
	p := path.Clean("/" + strings.TrimSpace(given))
	if p == "/" {
		return "/", nil
	}
	for _, g := range granted {
		g = path.Clean(g)
		base := "/" + path.Base(g)
		switch {
		case p == g || strings.HasPrefix(p, g+"/"):
			return base + strings.TrimPrefix(p, g), nil
		case p == base || strings.HasPrefix(p, base+"/"):
			return p, nil
		}
	}
	return "", fmt.Errorf("%s is outside the granted folders %s", given, strings.Join(granted, ", "))
}
