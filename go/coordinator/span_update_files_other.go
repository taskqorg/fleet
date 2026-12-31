//go:build !linux

package main

func readUpdaterBatch(string, string, string, uint32) ([]byte, bool) { return nil, false }
