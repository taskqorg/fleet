//go:build !linux

package updatedrain

import (
	"context"
	"errors"
	"net"
	"time"
)

func ListenTriggerDropStart(func(int, int) bool, func(int, uint32) time.Time) (func(), error) {
	return nil, errors.New("guarded trigger migration updater is Linux-only")
}

func RequestTriggerDropStart(context.Context, uint32) (time.Time, error) {
	return time.Time{}, errors.New("guarded trigger migration startup requires Linux Fleet")
}

func IsolatedTriggerDropDB(net.Conn) bool { return false }

func CheckProductionTriggerDropPeer(context.Context, net.Conn) error {
	return errors.New("the guarded PDS18 PostgreSQL endpoint requires Linux Fleet")
}
