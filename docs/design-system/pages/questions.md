# Questions

**App routes.** `/questions` opens the ordinary queue from the Fleet shell. `/questions/:code` opens a decision in the same work area. Retained ID links also work.

**Queue.** The project focus scopes open questions for people, including questions with no session and questions outside the visible Conversations window. The navigation badge counts these ordinary questions in focus. The focus indicator opens `?scope=outside` for the remaining ordinary questions, excluding ignored projects. The Only you view uses the owner-action read. Linked Problem escalations are omitted from the ordinary inbox and have their entry in Problems. Search and Asked order are in the URL. The idle pane summarizes the queue scope.

An open question shows only while its subject is live: its task (the question's task, its work-stall key's task or its Problem's task) is not completed, cancelled, failed or deleted, and its Problem is open and not deleted. A question with neither keeps showing. Every list and count of open questions (Questions and its badge, Home, Needs you, task, conversation and project counts, task detail, the daily summary and Telegram cards) reads the one predicate `question_subject_live`, whatever the reader's project scope; nothing is withdrawn. An open Questions list rereads when a task changes state, and every open view that lists or counts open questions (Questions and its badge, project Overview, Projects, a conversation, task, conversation and project cards) rereads when a Problem changes (T-FLT-1223). The Conversations list's waiting time reads the same predicate.

Open terminal failure triage decisions appear in Questions and count toward its badge under the same project scope; they stay while their task is failed and hide once it is completed or cancelled. The detail uses the existing Retry and Acknowledge actions when the current person is authorized to triage the failure.

**Detail.** A named question resolves in the actor’s scope and reads independently by question ID. A direct link can show an open, read-only, answered or withdrawn question. It uses the shared [decision block](../controls/decision-block.md) and opens the related task or conversation when one exists. A refusal hides the record. Unavailable reads offer retry when supported. A stale authorized read keeps its freshness marker.

Show the addressed recipient and preserve the prompt and readable attachments in read-only and answered states. A receipt shows the stored answer, actor and time with exact source links. Show answer controls only while the current offer is eligible. A failed write keeps the draft and its original answer for retry.

**Return.** Back or Close restores the source, including queue filters, focus and scroll. A direct link without a source offers Questions as its parent.

**Data.** `questions_list` reads the queue or an exact record. The shared decision block sends eligible answers through `questions_answer`.

## Blocks

- [App shell](../patterns/app-shell.md)
- [List and detail](../patterns/list-detail.md)
- [Filter bar](../controls/filter-bar.md)
- [Decision block](../controls/decision-block.md)
