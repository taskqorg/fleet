package main

import (
	"context"
	"slices"
	"time"

	"fleet/contract"
)

type loginBindingKey struct {
	host, account, binding string
}

type loginCodeSlot struct {
	host      string // the authenticated executor, which may be the native host's inspector
	startedAt int64
	expiresAt time.Time
	lastPoll  time.Time
	cancel    context.CancelFunc
	code      string
	pickedUp  bool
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
	now := time.Now()
	startedAt := time.UnixMilli(prompt.StartedAt)
	if startedAt.After(now) {
		startedAt = now
	}
	expiresAt := startedAt.Add(contract.AccountLoginWindow)
	if !now.Before(expiresAt) {
		return
	}
	ctx, cancel := context.WithDeadline(context.Background(), expiresAt)
	slot := &loginCodeSlot{host: executor, startedAt: prompt.StartedAt, expiresAt: expiresAt, lastPoll: now, cancel: cancel}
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

func (a *App) submitLoginCode(key loginBindingKey, startedAt *int64, code string) bool {
	a.pollMu.Lock()
	slot := a.loginCodes[key]
	now := time.Now()
	if slot == nil || !now.Before(slot.expiresAt) || now.Sub(slot.lastPoll) > 2*maxHostPollWait || slot.pickedUp || slot.code != "" ||
		(startedAt != nil && slot.startedAt != *startedAt) {
		a.pollMu.Unlock()
		return false
	}
	slot.code = code
	host := slot.host
	a.pollMu.Unlock()
	a.wakeHost(host)
	return true
}

// A waiting prompt can outlive its process. Only an executor that polls with the
// exact attempt can receive new submissions, and a later poll can withdraw it.
func (a *App) observeLoginPoll(host string, active []contract.AccountLoginAttempt) {
	a.pollMu.Lock()
	defer a.pollMu.Unlock()
	now := time.Now()
	for key, slot := range a.loginCodes {
		if slot.host != host {
			continue
		}
		if slices.Contains(active, key.attempt(slot.startedAt)) {
			slot.lastPoll = now
		} else {
			slot.lastPoll = time.Time{}
			slot.code = ""
		}
	}
}

func (key loginBindingKey) attempt(startedAt int64) contract.AccountLoginAttempt {
	return contract.AccountLoginAttempt{AccountId: key.account, Binding: key.binding, StartedAt: startedAt}
}

func (a *App) takeLoginCodes(host string, active []contract.AccountLoginAttempt) []contract.AccountLoginDelivery {
	if len(active) == 0 {
		return nil
	}
	a.pollMu.Lock()
	defer a.pollMu.Unlock()
	var out []contract.AccountLoginDelivery
	now := time.Now()
	for key, slot := range a.loginCodes {
		if slot.host != host || slot.code == "" || !now.Before(slot.expiresAt) {
			continue
		}
		attempt := key.attempt(slot.startedAt)
		for _, waiting := range active {
			if waiting == attempt {
				out = append(out, contract.AccountLoginDelivery{Attempt: attempt, Code: slot.code})
				slot.code = ""
				slot.pickedUp = true
				break
			}
		}
	}
	return out
}
