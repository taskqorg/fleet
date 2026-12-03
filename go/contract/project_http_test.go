package contract

import (
	"testing"
)

// The policy is used at enrollment and on the gateway. Invalid origins, auth and
// patterns must never create a broader grant than the owner wrote.
func TestProjectHTTPPolicy(t *testing.T) {
	base := "https://api.example.test:443/prefix/"
	valid := ProjectHTTPConfig{BaseUrl: base, Auth: "bearer", Allow: []ProjectHTTPRule{
		{Method: "GET", Path: "/reports/**"}, {Method: "POST", Path: "/reports"},
	}}
	if err := valid.ValidatePolicy(); err != nil {
		t.Fatal(err)
	}
	for _, origin := range []string{
		"http://api.example.test", "https://", "https://user@api.example.test", "https://api.example.test?",
		"https://api.example.test/#", "https://api.example.test/a/../b", "https://api.example.test/a%2fb",
		"https://api.example.test//b", "https://api.example.test:65536", "https://api.example.test:",
	} {
		c := valid
		c.BaseUrl = origin
		if c.ValidatePolicy() == nil {
			t.Errorf("accepted origin %q", origin)
		}
	}
	for _, name := range []string{"Host", "X-Forwarded-Host", "X-HTTP-Method-Override", "Content-Type", "Idempotency-Key", "X-Bad\r\nInjected"} {
		c := valid
		c.Auth, c.Header = "header", &name
		if c.ValidatePolicy() == nil {
			t.Errorf("accepted header %q", name)
		}
	}
	for _, route := range []string{"/report**", "/reports/*", "/reports/**/id", "/reports/../**", "/reports/%2e%2e", "//reports", "https://api.example.test"} {
		c := valid
		c.Allow = []ProjectHTTPRule{{Method: "GET", Path: route}}
		if c.ValidatePolicy() == nil {
			t.Errorf("accepted path pattern %q", route)
		}
	}
	for _, test := range []struct {
		method, path string
		allowed      bool
	}{
		{"GET", "/reports/a/b", true}, {"GET", "/reports/", true}, {"GET", "/reports", false},
		{"GET", "/reports-old/x", false}, {"POST", "/reports", true}, {"POST", "/reports/a", false},
		{"HEAD", "/reports/a", false},
	} {
		if got := valid.Allows(test.method, test.path); got != test.allowed {
			t.Errorf("%s %s allowed = %t", test.method, test.path, got)
		}
	}
}
