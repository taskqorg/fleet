# Balancing

Proposed for T-FLT-748. Balancing shows the first model in the caller’s ordinary coding order, the work already running or waiting, and which settings can affect new conversations.

## Layout

1. **Now** names the first model in the ordinary coding order or says when the order is unavailable. Availability for that agent kind includes a reason when its accounts or computers are unavailable. Show running counts by agent kind and queued counts by wait reason alongside. Missing observations read as unknown.
2. **Actual split** uses one [ShareBar](../controls/share-bar.md) for Now, 24h or 7d. The segments use subscription-equivalent weights from the selected window. A hatched, labelled “Locked” segment contains continuations and profiles fixed to one agent kind. Each execution contributes once. Spend owns cost totals.
3. **Agent kinds** lists the installation’s preference and return time for Codex, Claude and Antigravity. The owner and people with a full-access grant can set Prefer, Normal or Avoid. Show an effective personal preference beside the installation value when one applies. The readiness statement says yes, no with a cause, or unknown.
4. **Accounts** uses one row per verified real account. A [FillBar](../controls/fill-bar.md) shows quota used and each reset, with running count, signed-in computers, and computers where sign-in needs attention. Use and Do not use operate on the canonical account.
5. **Computers** shows running of available slots, with Use, Use last and Do not use. Unknown slots stay unknown.

On a phone, each row stacks its facts above its controls. Explain “Changes apply to new conversations only” beside the switches. Recent picks, model-class editing, project restrictions, Soonest reset ordering and model-level preferences sit below the switches under More settings. Live, System, and scoped Project Setup keep their routes.

## Controls

[Choice](../controls/choice.md) opens inline review. Choose One hour, Until this evening, Until its reset where a current reset exists, or Until I change it. In the proposal, evening means the next 18:00 in the director’s configured time zone. Show the specific return time before Apply and on the affected row after Apply. The agent kind editor previews the first ordinary coding model for the draft installation preference, including when the installation order stays the same. Preview uses the existing dry run. Apply sends the same value and resolved time. Undo restores the previous setting and expiry. Cancel and Apply restore focus to the originating switch and retain the pane's scroll. Read-only switches show the effective value and explain why editing is unavailable. OR-13, OR-14, OR-19, OR-49, OR-62, OR-66, OR-69.

## Scene

[Private stage-one scene](../../../packages/ui/book/scenes/pages/system/balancing/scene.json). The coordinator contract lives in [Work allocation](../../work-allocation.md#interface).

## Balancing amounts

Target for T-FLT-928. Show the next ten shares as ten labeled, color-coded tokens and a percentage sum. Show the last ten real starts alongside it on desktop and below it on a phone, newest first. Mark each fallback without relying on color and name the drawn kind, the reason it could not start and the actual kind. Show the preference order when shares are unset.

Editing makes each token a button that changes its kind. A draggable boundary changes adjacent counts and also works from the keyboard. Both strips fit the phone viewport and editable tokens wrap into two rows of five.

On the account used bar, mark the account's existing switch percentage. Drag the line or type the value. Both editors offer inline Preview, Apply, Cancel and Undo, with focus and scroll restored when the editor closes. See [Work allocation](../../work-allocation.md#owner-set-shares-and-account-lines).
