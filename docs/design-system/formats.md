# Formats

One way to show each kind of value, everywhere ([OR-28](owner-rules.md)). The formatter is `packages/ui/src/format.ts` (OR-2); a page never formats a value itself.

## Type

* **Sans** for words: names, titles, labels, facts on a row's second line (`.facts`), sentences, errors, setting values.
* **Mono** only for values a person compares character by character or reads down a column: codes and ids, paths, hashes and revisions, model ids, versions, commands, and numbers in a right-aligned column. A sentence is never mono, even inside a mono-styled part (a band, an error).
* **Mono capitals** only for section headings of one to three words (`IDENTITY`, `TOOLS`, `METHODS`). A longer heading is a sentence and goes in sans.
* Weights: 600 for the row title and headings, 500 for the author of a message and labels, 400 for everything else.

## Values

Times follow [OR-2](controls/number.md#rules-kept-here) (compact time), kept in the number spec.

| Kind | Shown as | Long form (tooltip, accessible name) | Helper |
|---|---|---|---|
| Entity code | `T-FLT-42` mono, directly after the name (OR-22); never a UUID or hash (OR-38); a kind without a code as its kind icon | Three forms, `code`, `chip` (icon in the state's tone) and `full` (with title and state); the live state; its card on hover and pinned on click (OR-44): details, preview, Open, copy code and UUID | `EntityCode` |
| Moment, in a list | Age: `now`, `40s`, `4m`, `2h`, `3d`, `12 Nov`, `12 Nov 2025`; plain, boxed only when it needs a look (OR-18) | `4 minutes ago`; exact time on hover | Live `Ago` / `AgeChip` |
| Moment, in copied text | `11 Nov 14:03`, year added when not this year | — | `stamp` |
| Duration | `120ms` (under a second), `40s`, `14m`, `1h 02m`, `3d 4h`; elapsed span (`elapsedMs`) and active execution wall time (`executionWallMs`) use the same formatter and carry distinct labels | words | `duration` |
| Count | `412`, `1,204`, `182k`; a lower bound as `≥ 182k` | exact | `count`, `Num` |
| Ratio | `6/8` (in use of total); never a sentence | `6 of 8 workers busy` | — |
| Money | `$0.02`, `$10.90`; estimated `≈ $0.38`; subscription list-price `≈ $0.38` + subscription mark; unpriced subscription `—` ("included in subscription"); unavailable `—` with reason; multi-currency `(currency, basis)` figures never summed; money in dollars is two figures that are never added (`spendOf`): paid through provider keys (measured, estimated) and the subscription list-price value, which reads "not billed"; neither counts an unavailable figure or one without a currency, and such a figure makes the pair incomplete ("at least"); both figures are always shown, a zero one too, and a sum over parts with a part that has none is incomplete (`sumSpend`); a stored `tokens` basis (tokens at list price) is estimated, and a basis Fleet does not know reads unavailable, never estimated (`basisOf`) | basis, currency and source | `money`, `Num`, `CostFigures`, `spendOf`, `basisOf` |
| Time value | A stored time (ISO text or epoch ms) is read once: missing or unreadable is the fallback the caller names (null by default; `0` where it sorts as the oldest), never a silent `0` or `NaN` | — | `timeOf` |
| Counted word | `1 session`, `3 sessions`, `1,240 tasks` | — | `plural` |
| Live clock | A page that redraws ages or time buckets reads one shared tick; it never starts its own timer | — | `useTick` |
| Score | `0.82`; spread as `0.82 (0.74–0.90)` | evaluator and count | `score`, `Num kind="score"` |
| Share | `40%` | `40 percent` | `percent` |
| Size | `4.2 GB` | bytes | `bytes` |
| State | Icon first in the row (OR-22); a word only in a detail head or a filter chip | state name and reason | `StateBadge` |
| Person | Name, else the email's local part (`alex`) | email | `author` |
| Agent | Harness mark, short model, effort: `opus-5.5 · high` | full model id | `AgentMark`, `agentLabel` |
| Who acted | The [signature](../contracts/signature.md), as the coordinator gives it; the interface adds only the product's icon | — | `HarnessMark` |
| Path | The file's stem (`web-research`) where the kind is known; scope and full path in the detail head | full path | — |
| Hash, revision | First 7 characters, mono | full hash | — |
| Counter block | Bold total `Σ 12`, then the breakdown; zero chips and all-zero blocks hidden (OR-29) | value per part | — |
| Failure cause | One plain sentence per cause from `contracts/vocabulary.json` `causes` (`The run stopped without reporting how it ended…`); a title takes its first clause. An unknown code reads the generic sentence (`The run failed. Read the detail.`). The stored code (`unknown:abandoned`) is never the text | the code, in the tooltip and copy only | `cause`, `causeOf`; served as `failure` (`contract.PlainCause`) |
| Unknown | `—` and the reason on hover; never `0`, never empty | reason | `Num` |

## Rows and columns

* A catalogue row's right slot holds one kind of value per list (a count, or an age), never a sentence and never a state word: the state is the icon.
* Column headers are one or two words and never wrap; numbers align right, words left.
* A long name is cut at the end with the full text on hover; a path or id is cut in the middle or shown as its stem, never cut at the end into an unreadable stub.

## Copy

Copying one message or a selection writes two formats ([conversations](pages/conversations.md)):

* `text/plain`, light markdown: one header line per message, `**alex · 11 Nov 14:03**` or `**codex gpt-6.1-sol low · 11 Nov 14:04**`, then the body unchanged; code blocks stay fenced. Times are in the reader's zone.
* `text/html` with only `b`, `i`, `code`, `pre`, `a` and `br`, which Telegram, other chat apps, documents and editors keep.

Code: `packages/ui/src/clip.ts`; export of a selection: `thread_export` with `tz`.

## What each screen answers

The most important value comes first in a row and in a detail head; anything that answers none of these questions is noise and goes.

| Screen | The owner comes to | Values that matter, in order | Missing coordinator data |
|---|---|---|---|
| Projects | Configure project context and inspect project resource trends | Readiness, spend by currency and basis (`Totals` / `CostFigures`), usage trend over time (`AreaChart`), breakdown by dimension (`model`, `harness`, `pipeline_revision`, etc.), unknown/hidden counts | — |
| Conversations | Read and steer a conversation; inspect own, delegated, and spawned resources; copy messages | Who wrote each message and when; open questions; state of the running execution; own/delegated/spawned resources and per-boundary cost | Person names (only emails exist) |
| Tasks | See what needs a decision, what runs too long, what it costs and how execution rolled up | State, title and code, open question, age (red when too long), known resource totals (`elapsed` vs active wall, tokens, multi-currency/subscription cost), execution tree, delivery stage | — |
| Hosts | Is each host online and able to take work | Online and last seen, busy of total workers, queue, free store space, subscription limits; host daemon health strictly separated from active execution resources; telemetry findings in detail | — |
| Lab | Which variant is better and at what price | Score per variant against the baseline, spread, cost, time, trials done of planned, open ratings | Baseline marker and per-variant cost in `lab_experiment_get` |
| Agents | Which agent does what, on what, and whether it works | State, name, harness and model with effort, role; 30-day runs and cost; skills, tools, where it may run; per-revision usage | — |
| Pipelines | Change the flow; see why the last run failed and what revisions cost | Last run state and age, steps; 30-day runs and per-revision usage/cost; the failed step with its error and rerun choice | — |
| Catalogue | Which method a call uses and which is best | Recommended method, quality, time and cost per method with their basis, who it is recommended for | Per-method assessments from Lab |
| Delivery | Where delivery waits and since when | Count per stage, oldest age in stage (red past its limit), count over 24 hours, pull request title and number | The waiting worker itself (counted by pull request) |
| Results | Find and open what work produced | State, name, kind and size, task, age | — |
| API keys | Which keys are active and whether intake is open | Intake state, name, provider, active of in-use keys, holder | — |
