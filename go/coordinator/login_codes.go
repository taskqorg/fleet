package main

import (
	"context"
	"slices"
	"time"

	"fleet/contract"
)

const loginDeliveryLostText = "The authorization code did not reach the host. Start sign-in again."

type loginBindingKey struct {
	host, account, binding string
}

type loginCodeSlot struct {
	host         string // the authenticated executor, which may be the native host's inspector
	startedAt    int64
	expiresAt    time.Time
	lastPoll     time.Time
	cancel       context.CancelFunc
	code         string
	pickedUp     bool
	restarting   bool
	deliveryLost bool
	offeredOn    int64
	lastSequence int64
}

// observeLoginPrompt registers only a committed login receipt. The poll must also name the
// live attempt before it can pick up a code. No slot survives a coordinator restart.
func (a *App) observeLoginPrompt(key loginBindingKey, executor string, prompt contract.AccountLoginPrompt) {
	a.pollMu.Lock()
	defer a.pollMu.Unlock()

	if current := a.loginCodes[key]; current != nil {
		if current.startedAt > prompt.StartedAt || (current.startedAt == prompt.StartedAt && prompt.State == "waiting") {
			return
		}
		a.removeLoginCodeSlot(key, current)
	}
	if prompt.State != "waiting" || prompt.NeedsCode == nil || !*prompt.NeedsCode {
		return
	}
	a.addLoginCodeSlot(key, executor, prompt.StartedAt)
}

// addLoginCodeSlot installs a slot while pollMu is held and expires it with the attempt.
func (a *App) addLoginCodeSlot(key loginBindingKey, executor string, startedAt int64) *loginCodeSlot {
	now := time.Now()
	started := time.UnixMilli(startedAt)
	if started.After(now) {
		started = now
	}
	expiresAt := started.Add(contract.AccountLoginWindow)
	if !now.Before(expiresAt) {
		return nil
	}
	ctx, cancel := context.WithDeadline(context.Background(), expiresAt)
	slot := &loginCodeSlot{host: executor, startedAt: startedAt, expiresAt: expiresAt, lastPoll: now, cancel: cancel}
	if a.loginCodes == nil {
		a.loginCodes = make(map[loginBindingKey]*loginCodeSlot)
	}
	a.loginCodes[key] = slot
	context.AfterFunc(ctx, func() {
		a.pollMu.Lock()
		defer a.pollMu.Unlock()
		if a.loginCodes[key] == slot {
			a.removeLoginCodeSlot(key, slot)
		}
	})
	return slot
}

func loginCodeInProgress() error {
	return &HTTPError{Code: 409, Msg: "An authorization code is already being processed.",
		Extra: struct {
			Reason string `json:"reason"`
		}{"login-code-in-progress"}}
}

// A retry closes old code intake even if queuing the replacement fails. Another
// start can resume the replacement, while a late receipt cannot reopen the old attempt.
func (a *App) reserveLoginRetry(key loginBindingKey, startedAt int64) error {
	a.pollMu.Lock()
	defer a.pollMu.Unlock()
	slot := a.loginCodes[key]
	switch {
	case slot == nil:
		slot = a.addLoginCodeSlot(key, key.host, startedAt)
		if slot == nil {
			return nil
		}
	case slot.startedAt != startedAt:
		return fail(409, "The sign-in changed. Check the current provider prompt.")
	case slot.code != "" || slot.pickedUp:
		return loginCodeInProgress()
	case slot.restarting:
		return nil
	}
	slot.restarting = true
	return nil
}

func (a *App) loginDeliveryLost(key loginBindingKey, startedAt int64) bool {
	a.pollMu.Lock()
	defer a.pollMu.Unlock()
	slot := a.loginCodes[key]
	return slot != nil && slot.startedAt == startedAt && slot.deliveryLost
}

func (a *App) removeLoginCodeSlot(key loginBindingKey, slot *loginCodeSlot) {
	slot.code = ""
	delete(a.loginCodes, key)
	slot.cancel()
}

func (a *App) clearLoginCode(key loginBindingKey, startedAt int64) {
	a.pollMu.Lock()
	defer a.pollMu.Unlock()
	if slot := a.loginCodes[key]; slot != nil && slot.startedAt <= startedAt {
		a.removeLoginCodeSlot(key, slot)
	}
}

func (a *App) submitLoginCode(key loginBindingKey, startedAt *int64, code string) error {
	a.pollMu.Lock()
	slot := a.loginCodes[key]
	now := time.Now()
	if slot == nil || !now.Before(slot.expiresAt) || slot.restarting || slot.deliveryLost || (startedAt != nil && slot.startedAt != *startedAt) {
		a.pollMu.Unlock()
		return fail(409, "This login is no longer waiting for a code. Start sign-in again if needed.")
	}
	if slot.pickedUp || slot.code != "" {
		a.pollMu.Unlock()
		return loginCodeInProgress()
	}
	if now.Sub(slot.lastPoll) > 2*maxHostPollWait {
		a.pollMu.Unlock()
		return fail(409, "This login is no longer waiting for a code. Start sign-in again if needed.")
	}
	slot.code = code
	host := slot.host
	a.pollMu.Unlock()
	a.wakeHost(host)
	return nil
}

// A waiting prompt can outlive its process. Only an executor that polls with the
// exact attempt can receive new submissions, and a later poll can withdraw it.
func (a *App) observeLoginPoll(host string, sequence int64, active []contract.AccountLoginAttempt) {
	a.pollMu.Lock()
	defer a.pollMu.Unlock()
	now := time.Now()
	for key, slot := range a.loginCodes {
		if slot.host != host || (sequence > 0 && sequence < slot.lastSequence) {
			continue
		}
		slot.lastSequence = max(slot.lastSequence, sequence)
		if slices.Contains(active, key.attempt(slot.startedAt)) {
			slot.lastPoll = now
			// Legacy executors also apply each reply before polling again.
			followsOffer := sequence > slot.offeredOn || (sequence == 0 && slot.offeredOn == 0)
			if slot.pickedUp && followsOffer {
				slot.pickedUp = false
				slot.deliveryLost = true
			}
		} else {
			slot.lastPoll = time.Time{}
			slot.code = ""
		}
	}
}

func (key loginBindingKey) attempt(startedAt int64) contract.AccountLoginAttempt {
	return contract.AccountLoginAttempt{AccountId: key.account, Binding: key.binding, StartedAt: startedAt}
}

func (a *App) takeLoginCodes(host string, sequence int64, active []contract.AccountLoginAttempt) []contract.AccountLoginDelivery {
	if len(active) == 0 {
		return nil
	}
	a.pollMu.Lock()
	defer a.pollMu.Unlock()
	var out []contract.AccountLoginDelivery
	now := time.Now()
	for key, slot := range a.loginCodes {
		if slot.host != host || slot.code == "" || !now.Before(slot.expiresAt) || (sequence > 0 && sequence < slot.lastSequence) {
			continue
		}
		attempt := key.attempt(slot.startedAt)
		for _, waiting := range active {
			if waiting == attempt {
				out = append(out, contract.AccountLoginDelivery{Attempt: attempt, Code: slot.code})
				slot.code = ""
				slot.pickedUp = true
				slot.offeredOn = sequence
				slot.lastSequence = max(slot.lastSequence, sequence)
				break
			}
		}
	}
	return out
}
