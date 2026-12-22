package main

import (
	"testing"
)

// Requirement: a conversation title never shows a raw URL (entity-card.md, OR-38): a pull request link becomes its
// reference, an issue link its repository and number, any other link its host and last path part.
func TestPlainTitle(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/taskqorg/fleet/pull/1207":                        "taskqorg/fleet#1207",
		"Live check: https://github.com/taskqorg/fleet/pull/1207/files — ok": "Live check: taskqorg/fleet#1207 — ok",
		"see https://github.com/a/b/issues/9.":                               "see a/b issue #9",
		"https://www.example.com/docs/guide?x=1#top":                         "example.com/guide",
		"http://host.test/": "host.test",
		"no link here":      "no link here",
	} {
		if got := plainTitle(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
