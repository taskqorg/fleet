//go:build !linux

package main

import "context"

func (*executor) heavyCacheReclaim(string) func(context.Context, heavyMemoryRefusal) { return nil }
