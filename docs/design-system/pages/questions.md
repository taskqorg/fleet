# Questions

**App routes.** `/questions` opens the ordinary queue from the Fleet shell. `/questions/:code` opens a decision in the same work area. Retained ID links also work.

**Queue.** The project focus scopes open questions for people, including questions with no session and questions outside the visible Conversations window. Problems retain their own workspace. Search and Asked order are in the URL. The idle pane summarizes the queue scope.

**Detail.** A named question resolves in the actor’s scope and reads independently by question ID. A direct link can show an open, read-only, answered or withdrawn question. It uses the shared [decision block](../controls/decision-block.md) and opens the related task or conversation when one exists. A refusal hides the record. Unavailable reads offer retry when supported. A stale authorized read keeps its freshness marker.

**Return.** Back or Close restores the source, including queue filters, focus and scroll. A direct link without a source offers Questions as its parent.

**Data.** `questions_list` reads the queue or an exact record. The shared decision block sends eligible answers through `questions_answer`.

## Blocks

- [App shell](../patterns/app-shell.md)
- [List and detail](../patterns/list-detail.md)
- [Filter bar](../controls/filter-bar.md)
- [Decision block](../controls/decision-block.md)
