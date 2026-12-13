package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

func TestAccountLoginCodeStdin(t *testing.T) {
	for _, want := range []string{"signed-in", "failed"} {
		t.Run(want, func(t *testing.T) {
			const code = "invented-one-time-code#stdin-fixture"
			dir := t.TempDir()
			cli := filepath.Join(dir, "claude")
			action := "exit 0\n"
			if want == "failed" {
				action = "exit 1\n"
			}
			mock := `#!/bin/sh
printf 'Open https://provider.example.invalid/login\nPaste code here if prompted > '
IFS= read -r code
[ "$code" = 'invented-one-time-code#stdin-fixture' ] || exit 2
printf 'Echo %s\n' "$code"
` + action
			if err := os.WriteFile(cli, []byte(mock), 0o700); err != nil {
				t.Fatal(err)
			}
			reg := map[string]registryEntry{"claude": {
				Harness: "claude", Home: dir, NativeHome: dir, Executable: cli, Readiness: "unknown",
			}}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db := journal(t)
			defer db.Close()
			e := &executor{db: db, ex: db, host: "windows", stopCtx: ctx}
			command := typedCommand(M{"id": "login-command", "executionId": "login-execution", "kind": "account-inspect"})
			binding := "claude"
			if err := e.accountLogin(command, contract.AccountInspectPayload{
				AccountId: "fixture", Binding: &binding, Harness: "claude",
			}, reg, nil); err != nil {
				t.Fatal(err)
			}
			active := e.activeAccountLogins()
			if len(active) != 1 {
				t.Fatal("mock did not produce a pending authorization prompt")
			}
			attempt := active[0]
			value, ok := e.accountLogins.Load(attempt)
			if !ok {
				t.Fatal("mock process missing")
			}
			login := value.(*runningAccountLogin)
			wrong := attempt
			wrong.StartedAt--
			e.deliverLoginCodes([]contract.AccountLoginDelivery{{Attempt: wrong, Code: "invented-wrong-attempt"}})
			if len(e.activeAccountLogins()) != 1 {
				t.Fatal("a code for a stale prompt reached the current login")
			}
			e.deliverLoginCodes([]contract.AccountLoginDelivery{{Attempt: attempt, Code: code}})
			select {
			case final := <-login.finished:
				login.finished <- final // inspect the same outcome the process loop reports
			case <-ctx.Done():
				t.Fatal("mock login did not finish after stdin delivery")
			}
			if err := e.finishAccountLogins(); err != nil {
				t.Fatal(err)
			}
			if len(e.activeAccountLogins()) != 0 {
				t.Fatal("login still waiting after the child exited")
			}
			rows, err := db.Query("SELECT body FROM outbox WHERE route=? ORDER BY rowid", contract.RouteAccountsReport.Path)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var prompts []contract.AccountLoginPrompt
			for rows.Next() {
				var body string
				if err := rows.Scan(&body); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(body, code) {
					t.Fatal("echoed authorization code was journaled")
				}
				var receipt contract.AccountReceipt
				if err := json.Unmarshal([]byte(body), &receipt); err != nil {
					t.Fatal(err)
				}
				prompts = append(prompts, *receipt.AccountObservation.Login)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if len(prompts) != 2 || prompts[0].State != "waiting" || prompts[0].NeedsCode == nil ||
				!*prompts[0].NeedsCode || prompts[1].State != want || prompts[1].StartedAt != attempt.StartedAt {
				t.Fatalf("unexpected waiting or final observation: %+v", prompts)
			}
			if _, err := os.Stat(filepath.Join(dir, ".fleet-login.log")); !os.IsNotExist(err) {
				t.Fatal("login created an on-disk output log")
			}
		})
	}
}
