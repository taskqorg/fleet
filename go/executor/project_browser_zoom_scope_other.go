//go:build !linux

package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"

	"fleet/contract"
	"fleet/phaseadmission"
)

var errZoomScope = errors.New("private browser zoom requires Linux")

func questionsZoomRequest(*os.File, io.Writer) ([]byte, error) { return nil, errZoomScope }
func confirmQuestionsZoom(context.Context, heavyCommandClient, string, phaseadmission.Ticket, string, contract.QuestionsZoomLaunch) (*contract.QuestionsZoomReceipt, error) {
	return nil, errZoomScope
}

func waitZoomAdmission() (bool, error)                    { return false, errZoomScope }
func watchZoomSocket(context.CancelFunc)                  {}
func runZoomTransport([]string) error                     { return errZoomScope }
func cleanZoomUnit(context.Context, string) (bool, error) { return false, errZoomScope }
func dialAdmittedZoomUnit(context.Context, string, heavyLocalReply) (net.Conn, error) {
	return nil, errZoomScope
}
