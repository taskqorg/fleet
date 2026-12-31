//go:build !linux

package main

import (
	"context"
	"errors"
	"net"
)

var errZoomScope = errors.New("private browser zoom requires Linux")

func waitZoomAdmission() (bool, error)                    { return false, errZoomScope }
func watchZoomSocket(context.CancelFunc)                  {}
func runZoomTransport([]string) error                     { return errZoomScope }
func cleanZoomUnit(context.Context, string) (bool, error) { return false, errZoomScope }
func dialAdmittedZoomUnit(context.Context, string, heavyLocalReply) (net.Conn, error) {
	return nil, errZoomScope
}
