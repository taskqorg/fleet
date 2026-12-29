# Signature: who acted

Every place that names who acted shows one short signature. A person who reads it knows at a glance which agent it is, what it works on and for whom.

The function is `signatureOf` in `go/coordinator/signature.go`. History and Just now on Live show the interface form. Tasks, questions, conversations, Problems, agreement plans, access grants, project apps, the Lab, bots, triggers, definitions, connections and the balance shares show the text form: who created, held, accepted, asked, answered, reported, checked, wrote, decided or changed. The replies carry it instead of the stored login; the login stays in the row, where rights read it. Where an agent reads a message or an answer as a record (`session_get`, `queue_list`, `questions`, `question_history`, `question_ask`, `connections_key_request`, `approval_ask`, `design_offer`, `design_review_get`, `design_unsealed_get`), `rightsOf` beside the signature says whose rights it has: a text of Fleet is never that person's own word. A tracker comment and a new issue that an outside session writes through Fleet, and a closed decision card in Telegram, are signed. So is whoever chose a design's pictures. `Not built:` the tracker comments of runs and of local connectors, which carry no line yet; until then a place keeps the form it has now.

## Form

Three parts in one order: **agent · work · for whom**.

The [Fleet glossary](../../contracts/README.md#fleet-glossary) names these concepts for controls and search.

| Part | Says | Form |
|---|---|---|
| Agent | The product that acts | Its icon in Fleet's interface. In text its code, `balanceToken` in `contracts/vocabulary.json`: `Cl`, `Cx`, `Ag`. A new product gets its code there |
| Work | What this actor is | An outside session: the first six letters of its title, else the name of its host. A run: its task code. A bot: its name |
| For whom | Who it works for | The person's short name. For a run that a bot or Fleet started: the bot's name or `Fleet`, also where Fleet's run has a person's rights, as a Lab trial that Fleet itself starts |

| Actor | Interface (`[ ]` is the icon) | Text |
|---|---|---|
| Outside session with a title | `[Claude] MASTER · Alex` | `Cl MASTER for Alex` |
| Outside session without one, on a Mac | `[Codex] Mac · Alex` | `Cx Mac for Alex` |
| Run on a task | `[Claude] T-FLT-1770 · Alex` | `Cl T-FLT-1770 for Alex` |
| Second run on that task | `[Claude] T-FLT-1770/2 · Alex` | `Cl T-FLT-1770/2 for Alex` |
| Run that a bot started | `[Claude] T-FLT-1770 · HAL0` | `Cl T-FLT-1770 for HAL0` |
| Bot | `[Claude] HAL0` | `Cl HAL0` |
| Person under their own sign-in | `Alex` | `Alex` |
| Fleet's own background work | `Fleet` | `Fleet` |
| Call with no run and no session | `unnamed · PDS18` | `unnamed PDS18` |

## Rules

1. **One word per part.** A title or a name is brought to Unicode NFC and keeps only letters and digits. A title is then cut to six whole letters of any alphabet. A name that Fleet keeps, of a host or a bot, is never cut. A task code is never cut and keeps its hyphens. Only Fleet adds the `/` of rule 3.
2. **No title: the host.** A session without a title, or with one that rule 1 leaves empty, is named by the display name of the host whose id its connection stated: `Mac`, `Windows`, `PDS18`. A stated machine that is no host in Fleet is not shown. Without a name, or when rule 5 refuses it, the word is `Session`.
3. **Never two alike at one time.** The finished signature is compared, without regard to case, with those of all live sessions. A session is live when it made a call in the last hour; one that comes back after longer is checked again at its next call. If the signature is taken, Fleet adds `/2`, `/3` and so on in one step. A run's number is its number on the task, reviews included, from the second run on.
4. **Stored with the action.** A session is the same session by its connection and the number Fleet issued, never by its title. A new title gives a new signature from that moment, checked by rules 3 and 5. An earlier action keeps the signature it was made under. A run gets its signature at its start.
5. **No borrowed shape.** A work part from a title or a host that equals a bot's name, `Fleet`, `unnamed`, `Session`, `for` or a product code is not used; rule 2 applies.
6. **Short names are unique.** A person has one short name of at most six letters, set once. No two people and bots share a name, without regard to case, and none has a word that rule 5 names.
7. **Subagents** carry their session's signature. Only the main session states the title; a subagent does not, because it shares the session and would rename it.
8. **The name is a label, the record is the proof.** Title, machine and an outside session's product are stated by the session. The connection, the session's number, model, host and time stay in Fleet's record and are never part of a signature. No right and no routing reads a signature; they read the record.
9. **Outside Fleet a signature comes with its record**, as a link or as a second line with the record's id.
10. **A bare person's name** means only that the action came under that person's own sign-in. A sign-in that several share names no person: it reads `unnamed`.
11. **All parts are on the row.** A row whose title starts with the run's task code, alone or after its conversation's code (`C-FLT-1 · T-FLT-2 Title`), shows the icon, the `/2` if any and "for whom" beside the title, and does not print the code twice.
12. **A renamed bot** changes no signature of its earlier runs: a run keeps the name its bot had when the run started.

In text one ASCII space separates the words, and no word is empty or holds a space:

```text
agent     = "Cl" | "Cx" | "Ag"
signature = agent SP work SP "for" SP whom     ; a run or a session
          | agent SP bot                       ; a bot
          | person                             ; a person under their own sign-in
          | "Fleet"
          | "unnamed" [SP host]        ; the host when the record has one
```

## Where it stands

| Place | Form |
|---|---|
| Every list, card and page of Fleet | Interface form; one click opens the record |
| Tracker comment, and a new issue's description | Last line `— Cl MASTER for Alex`, the signature being a link to Fleet's record |
| Tracker field change | Fleet's record only |
| Commit, pull or merge request | `Fleet-Actor: Cl MASTER for Alex` and `Fleet-Record: <record id>`, beside `Co-Authored-By`. The actor that made the change signs it; a run that only publishes is named in the publishing record |
| Telegram notice | Text form; the notice's own link opens the record |
| Server log, request header, database application name | The record's id only |

## One source

- One coordinator function gives an actor its signature and builds both forms. No page, connector or script formats an actor's name itself, and the interface draws only the icon.
- Only Fleet writes the lines outside Fleet. An agent does not sign by hand where Fleet signs.
- Other documents link here and do not repeat the rule. In review: an actor's name comes only from the signature function.
