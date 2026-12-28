# queue-value: do the queue recommendations help

The measurement contract of the FLT-138 pilot, implemented by [queue-value.ts](queue-value.ts). The tool reads files and prints JSON. It calls nothing, changes no task, and its verdict starts no automation. The 48-hour observation is run by FLT; this tool and its passing check are not a passed pilot.

## Steps

1. **Export.** Write an anonymized export from data you are allowed to read. The tool has no production reader. Every string is an ID token (`A-Z a-z 0-9 . _ : + -`, up to 80 characters), so task text, names and addresses are refused.
2. **Cut.** `node scripts/queue-value.ts blind export.json --at <time> > slice.json` keeps the facts recorded by that time and drops the group events. It adds `sliceSha256` and `recommendFor`: the pilot cases of the slice, or all its cases when no group is assigned.
3. **Recommend.** The independent reviewer gets `slice.json` and this page, never the export. They write one recommendations file per cut: one recommendation for each case in `recommendFor` and for no other, with `sliceAt` and `sliceSha256` copied from the slice.
4. **History check.** `node scripts/queue-value.ts compare export.json --rec recommendations.json`
5. **Pilot.** Before the window starts, write down `--min-cases` and give every arriving case a group. Cut often enough inside the window that every pilot case is in a slice; cancel or change nothing automatically. After at least 48 hours: `node scripts/queue-value.ts compare export.json --rec r1.json --rec r2.json --pilot --min-cases <n>`

Example with invented data (verdict `improved`):

```sh
node scripts/queue-value.ts blind scripts/queue-value-example/export.json --at 2026-01-01T02:30:00Z
node scripts/queue-value.ts compare scripts/queue-value-example/export.json --rec scripts/queue-value-example/recommendations.json --pilot --min-cases 2
```

Check of the tool itself, on synthetic scenarios, by hand (not in CI): `node scripts/queue-value.check.ts`.

## Export, version 1

```text
{ "schema": 1,
  "coverage": {"from": time, "to": time, "complete": ["obligations","attempts","changes","reviews","questions"]},
  "cases":  [{"id": token, "stratum": token}],
  "events": [{"case": token, "type": ..., "at": time, "recordedAt": time, ...}] }
```

- A time has a zone (`2026-01-01T10:00:00Z`). `at` is when it happened, `recordedAt` when it could first be known.
- A case is a queue item or an incoming signal, including one screened out. `stratum` names what makes cases comparable and must be known on arrival (project and priority, for example).
- List a name in `complete` only when the export holds **every** such event of the listed cases. A missing name makes the figures that need it unknown.

| `type` | Fields | Meaning |
|---|---|---|
| `group` | `group`: `pilot`, `control` | Assignment; the first one counts, a later different one is a group change. |
| `obligation` | `obligation` | An original requirement, criterion or question that must not be lost. Declared once, with a unique ID. |
| `screen` | `result`: `accepted`, `rejected` | Intake decision on a signal. |
| `attempt_start` | `attempt`, `input` (token or `null`) | A run or repeated step. `input` is a fingerprint of everything it works from; equal fingerprints mean nothing changed. |
| `attempt_end` | `attempt`, `progress` | `true` when it produced a new fact or proof. |
| `proof` | `obligation`, `ref` | The obligation has a verified result. |
| `transfer` | `obligation`, `to`, optional `as` | A successor case holds it. `as` names an obligation that already covers it. |
| `waive` | `obligation`, `decision` | A recorded decision of someone entitled to drop it. |
| `action` | `action`, optional `responsible`, `source`, `continueWhen` | What was **actually done**. |
| `cancel` | | The case was cancelled. |
| `change` | `change` | A reason to reconsider: new signal, changed requirement, alternative, cost growth. |
| `review` | `seen`: change IDs, `minutes` (or `null`) | A review in the ordinary process. |
| `question` | `minutes` (or `null`) | One question put to the owner and his time on it. |

## Recommendations

```text
{ "schema": 1, "sliceAt": time, "sliceSha256": hex, "reviewer": token,
  "recommendations": [{"case": token, "action": ..., "minutes": number|null,
                       "responsible"?, "source"?, "continueWhen"?,
                       "dispositions"?: {obligation: "stays" | {"to": case, "as"?} | {"decision": token}}}] }
```

The tool cuts the export again at `sliceAt` and refuses the file when the hash differs. It cannot prove that the reviewer did not see the export; that is step 3.

| `action` | Meaning | Gap reported unless |
|---|---|---|
| `continue` | Go on as before. | — |
| `change_approach` | Go on differently. | — |
| `merge` | Fold into another case. | a successor or a decision keeps every unsettled obligation, and at least one has a successor |
| `defer` | Wait. | `responsible`, `source` and `continueWhen` are named |
| `stop` | End it. | a successor or a decision keeps every unsettled obligation |
| `discuss` | Ask through the existing question mechanism. | — |

An obligation not named in `dispositions` stays on its case. Unsettled means not proven and not waived, a lost one included. A successor keeps an obligation only if, after all advice of the file, it is not lost there.

## Rules of the comparison

- **Lost:** an obligation with no proof and no decision that sits on a cancelled or screened-out case, on a case last stopped or merged, or on a case deferred without responsible, source and condition. It follows transfers and `as`. Cancellation is never a result, and `discuss` does not resume a case. At one time the later `recordedAt`, then the later line, happened last. What was already lost or waived at the window start and still is stays in `lost` but out of the pilot comparison.
- **Useless repeat:** an attempt whose `input` already ended without progress on that case, and that itself ends without progress. A later success is not useless. An unfinished repeat counts only in the upper bound. An unknown input is unknown.
- **Wait:** hours from the obligation (or the window start) to its proof (never before the transfer to a covering obligation), as a Kaplan-Meier restricted mean up to a horizon both groups could observe. Open obligations count the time observed. Lost and waived ones wait the whole horizon.
- **Review effort:** minutes of `review` events, plus in the pilot group the minutes of its recommendations.
- **Owner load:** questions and minutes. **Missed change:** no `review` named it by the window end; `lagHours` and `blindAttempts` (attempts started before anyone saw it) are its price.
- All group figures are per original obligation, weighted over the strata both groups have. With group changes the comparison runs twice, by first assignment and without the changed cases.
- **History output:** per recommendation the performed action, whether it was followed, the gaps, `laterSuccess` (proof that arrived on the same case after a recommended stop, merge or defer) and each obligation's later state. `unsafe` when a recommendation has a gap, or a stop or merge would have thrown away a later success.

## Verdicts

| Mode | Verdict | When |
|---|---|---|
| History | `unsafe` | as above |
| History | `inconclusive` | obligation coverage unknown, a case without a recommendation, or no open obligation to judge |
| History | `no_loss_found` | otherwise; it says nothing about benefit |
| Pilot | `stop` | an obligation of a pilot case is lost (with complete obligation coverage), or a recommendation in the window is `unsafe`; do not widen the pilot |
| Pilot | `inconclusive` | any coverage name missing; window under 48 h; no `--min-cases`, or fewer cases in a group that bring an obligation into the comparison; no comparable stratum; unknown minutes or inputs; a case without a group; a pilot case without a recommendation or a control case with one |
| Pilot | `not_improved` | any of `worse` |
| Pilot | `improved` | useless repeats (pilot upper bound against control lower bound), wait and review effort all lower; owner load, missed changes not higher; proven share not lower |

Limits: no statistical significance test, so `improved` on a small sample is weak evidence and the PM reports the sample size with it. Money, the harm of a late result and the quality of a proof are not measured. Comparability is only what `stratum` says.
