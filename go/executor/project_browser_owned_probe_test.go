package main

import (
	"context"
)

// Fixtures use fake browser files; the real owned launch is covered below with a local process.
func init() {
	ownedLaunchProbe = func(context.Context, string, string) error { return nil }
}
