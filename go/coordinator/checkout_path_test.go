package main

import "testing"

func TestSameCheckoutPathIgnoresTrailingSlash(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"/src/app", "/src/app", true}, {"/src/app/", "/src/app", true}, {"/src/app", "/src/app/", true},
		{"/src/app/", "/src/app/", true}, {"/src/app/x", "/src/app", false}, {"/src/apps", "/src/app", false}} {
		if got := sameCheckoutPath(c.a, c.b); got != c.want {
			t.Errorf("sameCheckoutPath(%q,%q)=%v", c.a, c.b, got)
		}
	}
}
