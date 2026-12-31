package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"fleet/contract"
)

type localTokenSums struct{ in, cacheRead, cacheWrite, out int64 }
type localUsageKey struct{ day, model string }

func (a localTokenSums) add(b localTokenSums) localTokenSums {
	return localTokenSums{a.in + b.in, a.cacheRead + b.cacheRead, a.cacheWrite + b.cacheWrite, a.out + b.out}
}

func (e *executor) runLocalUsage(cmd contract.Command) error {
	var days []string
	if cmd.LocalUsage != nil {
		for _, d := range cmd.LocalUsage.Payload.Days {
			if _, err := time.Parse(time.DateOnly, d); err == nil && !slices.Contains(days, d) {
				days = append(days, d)
			}
		}
	}
	slices.Sort(days)
	home, err := os.UserHomeDir()
	if len(days) == 0 || err != nil || home == "" {
		return e.finishReceipt(cmd, "failed", "", nil, nil, "invalid local-usage request or home")
	}
	fleetSessions := map[string]bool{}
	if rs, err := e.db.Query("SELECT native FROM sessions WHERE native <> ''"); err == nil {
		for rs.Next() {
			var id string
			if rs.Scan(&id) == nil && id != "" {
				fleetSessions[id] = true
			}
		}
		_ = rs.Close()
	}
	var homes []string
	for _, h := range []string{e.root, os.Getenv("CLAUDE_CONFIG_DIR"), os.Getenv("CODEX_HOME"), os.Getenv("FLEET_CODEX_HOME")} {
		if abs, err := filepath.Abs(h); h != "" && err == nil {
			homes = append(homes, abs)
		}
	}
	rows, notRead := scanLocalUsage(home, days, fleetSessions, homes)
	receipt := contract.Receipt{HostId: e.host, CommandId: cmd.Id(), ExecutionId: cmd.ExecutionId(), Status: contract.ReceiptStatusCompleted}
	if len(rows) == 0 && len(notRead) > 0 {
		reason := strings.Join(notRead, "; ")
		receipt.Status, receipt.Error = contract.ReceiptStatusFailed, &reason
	} else {
		receipt.LocalUsage = rows
	}
	return e.inTx(func() error {
		if err := queueTo(e.ex, contract.RouteReceipts, receipt); err != nil {
			return err
		}
		_, err := e.ex.Exec("UPDATE commands SET terminal=1 WHERE id=?", cmd.Id())
		return err
	})
}

func insideAnyDir(path string, roots []string) bool {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	for _, r := range roots {
		if rel, err := filepath.Rel(r, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func scanLocalUsage(home string, days []string, fleetSessions map[string]bool, fleetHomes []string) ([]contract.LocalUsageRow, []string) {
	want := make(map[string]bool, len(days))
	for _, d := range days {
		want[d] = true
	}
	var out []contract.LocalUsageRow
	var notRead []string
	for _, h := range []struct {
		name, dir string
		scan      func(string, map[string]bool, map[string]bool) (map[localUsageKey]localTokenSums, bool)
	}{
		{"claude", filepath.Join(home, ".claude", "projects"), scanClaudeLocalUsage},
		{"codex", filepath.Join(home, ".codex", "sessions"), scanCodexLocalUsage},
	} {
		if insideAnyDir(h.dir, fleetHomes) {
			continue
		}
		if sums, denied := h.scan(h.dir, want, fleetSessions); denied {
			notRead = append(notRead, h.name+": not read")
		} else {
			out = append(out, localUsageRows(h.name, days, sums)...)
		}
	}
	return out, notRead
}

func localUsageRows(harness string, days []string, sums map[localUsageKey]localTokenSums) []contract.LocalUsageRow {
	var out []contract.LocalUsageRow
	for _, day := range days {
		var models []string
		for k := range sums {
			if k.day == day {
				models = append(models, k.model)
			}
		}
		if len(models) == 0 {
			out = append(out, contract.LocalUsageRow{Harness: harness, Day: day})
			continue
		}
		slices.Sort(models)
		for _, m := range models {
			s := sums[localUsageKey{day, m}]
			out = append(out, contract.LocalUsageRow{Harness: harness, Day: day, Model: m,
				InputTokens: s.in, CacheReadTokens: s.cacheRead, CacheWriteTokens: s.cacheWrite, OutputTokens: s.out})
		}
	}
	return out
}

func walkJSONL(root string, fileFn func(name string, eachLine func(func([]byte) bool) bool)) bool {
	denied := false
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				denied = true
				return filepath.SkipAll
			}
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		fileFn(d.Name(), func(fn func([]byte) bool) bool {
			f, err := os.Open(path)
			if err != nil {
				denied = denied || errors.Is(err, fs.ErrPermission)
				return denied
			}
			defer f.Close()
			r := bufio.NewReaderSize(f, 64*1024)
			for {
				line, err := r.ReadBytes('\n')
				if len(line) > 0 && !fn(line) {
					return false
				}
				if err != nil {
					denied = denied || (!errors.Is(err, io.EOF) && errors.Is(err, fs.ErrPermission))
					return denied
				}
			}
		})
		if denied {
			return filepath.SkipAll
		}
		return nil
	})
	return denied || (err != nil && errors.Is(err, fs.ErrPermission))
}

func scanClaudeLocalUsage(root string, want, fleetSessions map[string]bool) (map[localUsageKey]localTokenSums, bool) {
	type resp struct {
		key  localUsageKey
		sums localTokenSums
	}
	byResp, sums := map[string]resp{}, map[localUsageKey]localTokenSums{}
	denied := walkJSONL(root, func(name string, each func(func([]byte) bool) bool) {
		if fleetSessions[strings.TrimSuffix(name, ".jsonl")] {
			return
		}
		each(func(line []byte) bool {
			var r struct {
				Type, Timestamp, SessionID, RequestID, UUID string
				Message                                     struct {
					ID, Model string
					Usage     *struct {
						Input      int64 `json:"input_tokens"`
						CacheRead  int64 `json:"cache_read_input_tokens"`
						CacheWrite int64 `json:"cache_creation_input_tokens"`
						Output     int64 `json:"output_tokens"`
					}
				}
			}
			if json.Unmarshal(line, &r) != nil {
				return true
			}
			if r.SessionID != "" && fleetSessions[r.SessionID] {
				return false
			}
			if r.Type != "assistant" || r.Message.Usage == nil {
				return true
			}
			ts, err := time.Parse(time.RFC3339Nano, r.Timestamp)
			if err != nil || !want[ts.UTC().Format(time.DateOnly)] {
				return true
			}
			u := r.Message.Usage
			s := localTokenSums{max(u.Input, 0), max(u.CacheRead, 0), max(u.CacheWrite, 0), max(u.Output, 0)}
			k := localUsageKey{ts.UTC().Format(time.DateOnly), cmp.Or(r.Message.Model, "unknown")}
			if id := cmp.Or(r.Message.ID, r.RequestID, r.UUID); id != "" {
				if p, ok := byResp[id]; !ok || s.out > p.sums.out || (s.out == p.sums.out && s.in+s.cacheRead+s.cacheWrite > p.sums.in+p.sums.cacheRead+p.sums.cacheWrite) {
					byResp[id] = resp{k, s}
				}
				return true
			}
			sums[k] = sums[k].add(s)
			return true
		})
	})
	if denied {
		return nil, true
	}
	for _, r := range byResp {
		sums[r.key] = sums[r.key].add(r.sums)
	}
	return sums, false
}

func scanCodexLocalUsage(root string, want, fleetSessions map[string]bool) (map[localUsageKey]localTokenSums, bool) {
	type seenKey struct {
		ts               string
		in, cached, out int64
	}
	type codexUsage struct {
		Input  int64 `json:"input_tokens"`
		Cached int64 `json:"cached_input_tokens"`
		Output int64 `json:"output_tokens"`
	}
	seen, sums := map[seenKey]bool{}, map[localUsageKey]localTokenSums{}
	denied := walkJSONL(root, func(_ string, each func(func([]byte) bool) bool) {
		var model string
		var prevIn, prevCached, prevOut int64
		each(func(line []byte) bool {
			var r struct {
				Timestamp, Type string
				Payload         json.RawMessage
			}
			if json.Unmarshal(line, &r) != nil {
				return true
			}
			switch r.Type {
			case "session_meta":
				var m struct{ ID, Model string }
				if json.Unmarshal(r.Payload, &m) == nil {
					if m.ID != "" && fleetSessions[m.ID] {
						return false
					}
					model = cmp.Or(m.Model, model)
				}
			case "turn_context":
				var tc struct{ Model string }
				if json.Unmarshal(r.Payload, &tc) == nil {
					model = cmp.Or(tc.Model, model)
				}
			case "event_msg":
				var ev struct {
					Type string
					Info *struct {
						Total *codexUsage `json:"total_token_usage"`
						Last  *codexUsage `json:"last_token_usage"`
					}
				}
				if json.Unmarshal(r.Payload, &ev) != nil || ev.Type != "token_count" || ev.Info == nil {
					return true
				}
				var inD, cacheD, outD int64
				var sk seenKey
				if u := ev.Info.Total; u != nil {
					cacheD, outD = max(u.Cached-prevCached, 0), max(u.Output-prevOut, 0)
					inD = max((u.Input-prevIn)-cacheD, 0)
					prevIn, prevCached, prevOut = u.Input, u.Cached, u.Output
					sk = seenKey{r.Timestamp, u.Input, u.Cached, u.Output}
				} else if u := ev.Info.Last; u != nil {
					cacheD, outD, inD = max(u.Cached, 0), max(u.Output, 0), max(u.Input-max(u.Cached, 0), 0)
					sk = seenKey{r.Timestamp, u.Input, u.Cached, u.Output}
				} else {
					return true
				}
				if seen[sk] || (inD == 0 && cacheD == 0 && outD == 0) {
					return true
				}
				seen[sk] = true
				if ts, err := time.Parse(time.RFC3339Nano, r.Timestamp); err == nil && want[ts.UTC().Format(time.DateOnly)] {
					k := localUsageKey{ts.UTC().Format(time.DateOnly), cmp.Or(model, "unknown")}
					sums[k] = sums[k].add(localTokenSums{in: inD, cacheRead: cacheD, out: outD})
				}
			}
			return true
		})
	})
	if denied {
		return nil, true
	}
	return sums, false
}
