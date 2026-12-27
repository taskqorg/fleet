# Balancing

System › Balancing shows who takes work, the work already running or waiting, and the settings for new conversations.

## Layout

1. **Who works** shows Coder, Recovery, Reviewer, Designer and PM. The main candidate has a larger row. Each agent shows 14 UTC days of starts, the count and median observed wall time. Missing readings say Unknown. Each comparison describes one dated case. An agent without a comparison says Not compared yet. The panels load independently of the rest of Balancing.
2. **New conversations** keeps the shares editor and the last ten starts. **Runs now** reports running counts and queued reasons.
3. **Agent kinds** shows installation preferences and any scheduled return times, effective personal preferences, and readiness.
4. **Accounts** keeps each verified account, quota and reset, running count and computer logins. **Computers** keeps running of available slots and the intake controls.

Panels read in pairs on wide panes and stack in order on narrow panes. The Reviewer panel names the independent reviewer rule. Designer names Codex as its only agent. Recovery shows the stronger model class in read-only order because recovery continues on the existing harness.

## Controls

Coder and PM offer **Change** to architects and full-access people. The inline editor names who goes first, the effect on reviewer selection for Coder, and that shares apply first and changes govern new conversations. Save writes the existing model-class definition and Undo restores its previous content immediately as another revision. If the undone edit later ships, Fleet keeps the restored order active and sends it to the repository. The editor keeps an existing separate definition draft. Cancel and Save return focus to Change and preserve the pane's scroll. Existing definition conflicts refuse a save or undo.

The agent-kind [Choice](../controls/choice.md) offers One hour, Until this evening, Until its reset where a current reset exists, and Until I change it. Prefer starts with Until I change it selected. Selecting a saved timed Prefer reopens its editor so it can become permanent. Avoid starts with One hour selected. Normal clears an existing preference. Accounts and computers retain their existing return-time options. The preview shows the resolved return time or that the preference stays until changed. Preview and Undo use the existing balance operations. OR-13, OR-14, OR-19, OR-49, OR-62, OR-66, OR-69.

## Scene

[Private stage-one scene](../../../packages/ui/book/scenes/pages/system/balancing/scene.json). The coordinator contract lives in [Work allocation](../../work-allocation.md#interface).

## Balancing amounts

Target for T-FLT-928. Show the next ten shares as ten labeled, color-coded tokens and a percentage sum. Show the last ten real starts alongside it on desktop and below it on a phone, newest first. Mark each fallback without relying on color and name the drawn kind, the reason it could not start and the actual kind. Show the preference order when shares are unset.

Editing makes each token a button that changes its kind. A draggable boundary changes adjacent counts and also works from the keyboard. Both strips fit the phone viewport and editable tokens wrap into two rows of five.

On the account used bar, mark the account's existing switch percentage. Drag the line or type the value. Both editors offer inline Preview, Apply, Cancel and Undo, with focus and scroll restored when the editor closes. See [Work allocation](../../work-allocation.md#owner-set-shares-and-account-lines).
