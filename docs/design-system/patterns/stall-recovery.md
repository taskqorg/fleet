# Task recovery

Home and normal Live offer **Select recovery items** when they contain a current task stall decision addressed to the owner. Individual cards and work rows keep their existing controls. Wall stays passive.

Each action shows how many selected tasks it can affect. Retry, Diagnose and Master investigates apply directly. A decision offers Diagnose only when a Problems duty bot or an unpaused project PM bot would take the turn now; otherwise it offers Master investigates, which queues an addressed item to the task's master (its managing bot, else the project's PM bot), and the action is shown only while some task offers it. When duty resumes, the card is regenerated with Diagnose. Cancel stays when it is the only eligible choice. Cancel lists the exact task codes before applying. Dismissal keeps the selection and returns focus to Cancel. Changing the project scope dismisses confirmation and hides results from outside the current scope (OR-34).

Results name the effect or refusal for each task. A confirmed refusal leaves the task eligible for whatever its refreshed decision allows. An unknown outcome links to the task and stays out of the selection until reconciled. Results remain available when the section is reopened or the operator returns to the page. Returning from task detail restores the opener and the scroll position.

The coordinator exposes the typed choices of addressed decisions within the current view's scope. Each selected answer uses the individual answer transaction and settles independently.
