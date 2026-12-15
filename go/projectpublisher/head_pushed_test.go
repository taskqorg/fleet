package projectpublisher

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestHeadPushedByPublisher(t *testing.T) {
	head := strings.Repeat("a", 40)
	for _, c := range []struct {
		name, body string
		code       int
		want       bool
	}{
		{"publisher push", `[{"after":"` + head + `","actor":{"login":"` + Actor + `"}}]`, 200, true},
		{"person push", `[{"after":"` + head + `","actor":{"login":"invented-maintainer"}}]`, 200, false},
		{"other head", `[{"after":"` + strings.Repeat("b", 40) + `","actor":{"login":"` + Actor + `"}}]`, 200, false},
		{"unreadable", `{}`, 403, false},
	} {
		g := github{installation: &installation{do: func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("ref") != "refs/heads/invented-branch" || !strings.HasSuffix(req.URL.Path, "/activity") {
				t.Fatalf("unexpected request %s", req.URL)
			}
			return &http.Response{StatusCode: c.code, Body: io.NopCloser(strings.NewReader(c.body))}, nil
		}}, token: token{value: "invented"}}
		if got := g.headPushedByPublisher(context.Background(), "invented-branch", head); got != c.want {
			t.Fatalf("%s: got %t", c.name, got)
		}
	}
}
