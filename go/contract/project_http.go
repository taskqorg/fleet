package contract

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const ProjectHTTPProvider = "project-http"
const ProjectHTTPSiteTool = "site_call"

// ProjectHTTPSiteOnly is an explicit service-only grant. Ordinary HTTP grants keep their existing tools.
func ProjectHTTPSiteOnly(provider string, tools []string) bool {
	return provider == ProjectHTTPProvider && len(tools) == 1 && tools[0] == ProjectHTTPSiteTool
}

// ProjectHTTPSiteService identifies the project-bound coordinator token minted for the named connection.
func ProjectHTTPSiteService(connection, execution, project, actor, director string) bool {
	suffix, named := strings.CutPrefix(execution, connection+"-read:")
	return actor == "coordinator" && director == "" && project != "" && project != "*" && named && suffix != ""
}

var (
	projectHTTPPath   = regexp.MustCompile(`^/[A-Za-z0-9._~/\-]*$`)
	projectHTTPHost   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?\.?$`)
	projectHTTPHeader = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_` + "`" + `|~-]+$`)
)

// ProjectHTTPMethod reports whether the request is supported and may carry a JSON body.
func ProjectHTTPMethod(method string) (supported, bodyAllowed bool) {
	switch method {
	case http.MethodGet, http.MethodHead:
		return true, false
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true, true
	default:
		return false, false
	}
}

// ValidProjectHTTPPath accepts only paths that can be appended verbatim without URL
// parsing or normalization changing the origin or the allowed path segments.
func ValidProjectHTTPPath(path string) bool {
	if !projectHTTPPath.MatchString(path) || strings.Contains(path, "//") {
		return false
	}
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func (c ProjectHTTPConfig) ValidatePolicy() error {
	u, err := url.Parse(c.BaseUrl)
	if err != nil || !strings.HasPrefix(c.BaseUrl, "https://") || u.Hostname() == "" ||
		u.User != nil || strings.ContainsAny(c.BaseUrl, "?#%") ||
		u.Path != "" && !ValidProjectHTTPPath(u.Path) ||
		net.ParseIP(u.Hostname()) == nil && !projectHTTPHost.MatchString(u.Hostname()) {
		return errors.New("http.baseUrl must be an HTTPS origin with an optional canonical base path")
	}
	if u.Host != u.Hostname() && u.Host != "["+u.Hostname()+"]" {
		if p, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || p == 0 {
			return errors.New("http.baseUrl has an invalid port")
		}
	}
	switch c.Auth {
	case "bearer":
		if c.Header != nil {
			return errors.New("http.header is only allowed with header authentication")
		}
	case "header":
		if c.Header == nil || !validProjectHTTPHeader(*c.Header) {
			return errors.New("http.header must name a permitted credential header")
		}
	default:
		return errors.New("http.auth must be bearer or header")
	}
	for _, rule := range c.Allow {
		methodOK, _ := ProjectHTTPMethod(rule.Method)
		path, wildcard := strings.CutSuffix(rule.Path, "**")
		if !methodOK || !ValidProjectHTTPPath(path) || wildcard && !strings.HasSuffix(path, "/") {
			return errors.New("http.allow requires supported methods and exact paths or subtrees ending in /**")
		}
	}
	return nil
}

func validProjectHTTPHeader(name string) bool {
	name = strings.ToLower(name)
	if !projectHTTPHeader.MatchString(name) || strings.HasPrefix(name, "x-forwarded-") || strings.HasPrefix(name, "content-") {
		return false
	}
	switch name {
	case "host", "forwarded", "connection", "upgrade", "te", "trailer", "transfer-encoding",
		"expect", "accept-encoding", "cookie", "proxy-authorization", "proxy-connection",
		"x-http-method", "x-http-method-override", "x-method-override", "x-original-url", "x-rewrite-url",
		"idempotency-key", "x-idempotency-key":
		return false
	default:
		return true
	}
}

func (c ProjectHTTPConfig) Allows(method, path string) bool {
	for _, rule := range c.Allow {
		if rule.Method != method {
			continue
		}
		if prefix, wildcard := strings.CutSuffix(rule.Path, "**"); wildcard {
			if strings.HasPrefix(path, prefix) {
				return true
			}
		} else if rule.Path == path {
			return true
		}
	}
	return false
}
