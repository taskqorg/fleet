//go:build !linux

package main

import (
	"errors"
	"os"
)

func openQuestionsZoomCredential() (*os.File, error) {
	return nil, errors.New("protected Questions zoom credentials require Linux")
}
