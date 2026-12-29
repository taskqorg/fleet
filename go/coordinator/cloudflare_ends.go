package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"fleet/obs"
)

const (
	// fleetMachinesToken is the Access service token with which every executor reaches the gateway. Each host keeps it in
	// its own file, so the coordinator's store does not name it (fleet-connections.md).
	fleetMachinesToken = "fleet-machines"
	// tokenEndWarn: Fleet extends a token 30 days before its end. One that still ends a day later was not extended.
	tokenEndWarn          = serviceGrantRenewBefore - 24*time.Hour
	cloudflareAPIEndCause = "problem:cloudflare-token-end:api"
)

// cloudflareTokenEnds reads when the service tokens of Fleet's Cloudflare account and its own API token end; no answer
// holds a secret. It extends the tokens that Fleet uses, which keeps their secret. Any other token that ends soon, and one
// that Fleet could not extend, has a Problem.
func cloudflareTokenEnds(ctx context.Context, a *App) error {
	cf, err := cloudflareAccountFromEnv()
	if err != nil || cf == nil {
		return err
	}
	tokens, err := serviceGrantList[serviceGrantToken](ctx, cf, "/service_tokens", cfPermServiceTokens, nil)
	if err != nil {
		return cloudflareUnread(ctx, err)
	}
	own, now := fleetServiceTokens(secretDir()), time.Now()
	type extension struct {
		name     string
		from, to time.Time
	}
	extended, problems := []extension{}, []Problem{}
	for _, t := range tokens {
		// A machine grant has its own renewal, and a person may pause that one: this pass never extends its token.
		machine := serviceGrantName.MatchString(t.Name)
		left, used := t.ExpiresAt.Sub(now), !machine && (own[t.ClientID] || t.Name == fleetMachinesToken)
		if t.ExpiresAt.IsZero() || left > serviceGrantRenewBefore || !used && left < -serviceGrantRenewBefore {
			continue // the last case ended long ago: nobody misses it
		}
		why := "Fleet has not extended it, because its own store does not hold it. Duty finds out who uses it, then extends it at Cloudflare or deletes it."
		if machine {
			why = "It belongs to a machine grant, whose own renewal has not extended it: the renewal is paused or failed, or the grant is gone. The owner decides under Machine access; nobody extends or deletes it at Cloudflare."
		} else if used {
			why = "Fleet uses it and could not extend it: it has ended, is disabled or does not run for one year. Duty renews it at Cloudflare."
			life, _ := time.ParseDuration(t.Duration)
			if left > 0 && life == serviceGrantDuration && (t.Enabled == nil || *t.Enabled) && t.LeakReportedAt == nil {
				reply := serviceGrantRefreshToken(ctx, cf, t)
				if reply.expires != nil {
					extended = append(extended, extension{t.Name, t.ExpiresAt, *reply.expires})
					continue
				}
				why = "Fleet uses it and could not extend it: " + reply.detail + ". Duty renews it at Cloudflare."
			}
		}
		if left <= tokenEndWarn {
			problems = append(problems, Problem{Cause: "problem:cloudflare-token-end:" + t.ID, RefreshText: true,
				Text: fmt.Sprintf("The Cloudflare service token %s ends on %s. %s", t.Name, t.ExpiresAt.UTC().Format(time.DateOnly), why)})
		}
	}
	end, endErr := cloudflareAPITokenEnd(ctx, *cf)
	if end != nil && end.Sub(now) <= serviceGrantRenewBefore {
		problems = append(problems, Problem{Cause: cloudflareAPIEndCause, RefreshText: true,
			Text: fmt.Sprintf("Fleet's own Cloudflare API token ends on %s. Without it Fleet cannot admit people or extend service tokens. The owner renews it: a new token with the same permissions in the file that FLEET_CLOUDFLARE_ACCESS_API_TOKEN_FILE names.", end.UTC().Format(time.DateOnly))})
	}
	err = a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
		for _, x := range extended {
			if err := audit(q, "service-token:"+x.name, "expiresAt", x.from, x.to, auditExtra{}); err != nil {
				return err
			}
		}
		return problemsSetObserved(q, "reconcile", "^problem:cloudflare-token-end:", problems, map[string]bool{cloudflareAPIEndCause: endErr != nil})
	})
	return errors.Join(err, cloudflareUnread(ctx, endErr))
}

// cloudflareAPITokenEnd asks Cloudflare about the token that asks: it belongs to the account or to a user. nil: no end.
func cloudflareAPITokenEnd(ctx context.Context, cf cloudflareAccountAPI) (*time.Time, error) {
	var token struct {
		ExpiresOn *time.Time `json:"expires_on"`
	}
	account := strings.TrimSuffix(cf.base, "/access")
	cf.base = account
	err := cf.call(ctx, http.MethodGet, "/tokens/verify", nil, "a readable end of its own", &token)
	if cloudflareUnread(ctx, err) != nil {
		cf.base = strings.TrimSuffix(account, "/accounts/"+cf.account)
		err = cf.call(ctx, http.MethodGet, "/user/tokens/verify", nil, "a readable end of its own", &token)
	}
	return token.ExpiresOn, err
}

// fleetServiceTokens: the client IDs of the tokens in the coordinator's store. An unreadable file names none, so its token
// is not extended.
func fleetServiceTokens(root string) map[string]bool {
	own := map[string]bool{}
	if id, _, ok := appsEdgeCredentials(); ok {
		own[id] = true
	}
	dir := filepath.Join(root, "project-browser")
	files, _ := os.ReadDir(dir)
	for _, file := range files {
		if name := file.Name(); name == "site-agents.json" || strings.HasSuffix(name, ".access.json") {
			if token, err := readBrowserToken(root, name); err == nil {
				own[token.ClientId] = true
			}
		} else if strings.HasSuffix(name, ".grant.json") {
			if id, err := siteGrantClientID(dir, name); err == nil && id != "" {
				own[id] = true
			}
		}
	}
	return own
}

// cloudflareUnread: when Cloudflare itself does not answer, the next pass asks again. A refusal stays a failure of the pass.
func cloudflareUnread(ctx context.Context, err error) error {
	var reply *cfHTTPError
	if err == nil || !(errors.As(err, &reply) && (reply.Status == 429 || reply.Status >= 500)) && !errors.Is(err, errCloudflareSilent) {
		return err
	}
	obs.From(ctx).Set("fleet.cloudflare.no_answer", err.Error())
	return nil
}
