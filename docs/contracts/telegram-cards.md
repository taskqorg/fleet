# PilotQ Telegram cards

PilotQ uses one presentation contract for owner actions and owner decisions, including design choices, access and action approvals. It applies to the private inbox, room cards, and their in-place edits. Routing, delivery, evidence and answer authority follow the [Telegram channel specification](../designs/fleet-telegram.md#private-decision-inbox).

The 2026-12-09 owner decision (“create all of them at once”, T-FLT-901) limits new owner cards to declared `owner_action` and `owner_decision` questions requiring that authority. Fleet keeps informational alarms and unattended stalls on the Problem list without issuing a person's card. Agents can still ask their own questions. Technical blockers route to an eligible PM or duty bot or the existing task recovery path. Delivered results use [task acceptance](task-lifecycle.md#result-selection-and-acceptance) and generate no PilotQ decision or reminder.

## Message

- Put the question code and task code on the first line, separated by ` · `. Use the stalled task code when supplied, then the project context or `Fleet` when there is no task code. Use a human-readable fallback for older questions without a code.
- Follow the header with concise context. Omit boilerplate section headings such as `Суть`, `Варианты`, `Последствия` and a standalone `Рекомендация:`. Include a material consequence of waiting when known.
- Use one-based numbers in stored option order. Each option line begins with `1.`, `2.`, and so on, followed by a concise consequence. Mark a recommended option inline with `★` and include the reason when available. Localized copy and later recommendations preserve the order. For legacy options without a supplied effect, give the action's known effect or point to Fleet for details.
- Keep symbols sparse and meaningful. Use `⚠` for intervention or an action requiring authorization, `★` for a recommendation and `✓` for an answer.
- Keep raw UUIDs, commit SHAs, serialized JSON and technical artifact URLs out of visible option copy, including labels, consequences, recommendation reasons and preview captions. Access-checked preview targets are links with readable captions.

## Buttons and previews

- Show numbered choices and callback buttons for `only-you` operator decisions with stored options. Mark the recommendation when available. An `only-you` decision without options, a secret request, an access request or a budget request uses the Fleet-only action card.
- Each option's button uses the same number and the form `1 · <label>`. Taps use the stored answer value. Stack long labels one per row and share a row for short options that fit. Put `Результат ↗` and `Открыть в Fleet ↗` together on the bottom row when both are available.
- A private design-preview question with one available image uses that photo as the card. With multiple images, use a numbered overview collage and put the overview and frame buttons above the decision buttons. A frame button shows the original image in the same message and keeps its caption and actions. Keep unavailable frames linked by name and technical draft files behind the question link. When no photo is available or Telegram definitively rejects the photo, send the text card with its fallback links.
- Fit photo captions within Telegram’s 1024-character limit after HTML parsing, counted conservatively in UTF-16 units. Preserve the question header and Fleet navigation when compacting. Keep the key summary ahead of numbered option effects and the consequence of waiting when allocating space. Use ellipses for copy that needs a shorter excerpt. The Fleet link opens the exact question and shows the full effects and consequences while the decision is open. Keep the reminder or closing status visible when present.
- A Fleet-only action retains its action link. A free-text question keeps its reply instruction.

## Failed tasks

Terminal task failure triage is visible on Home and the task. Existing sent cards keep their answer history. A genuine owner-only decision arising from a failure uses the same classification as any other question.

## Answered and withdrawn cards

Edit the original message in place. Keep its context, option numbering and available navigation. Remove the choice and frame buttons. On photo cards, edit the caption and keyboard in place. After a blank line, show `✓ Выбрано: <num> · <label> · <actor>, <time>`. `<actor>` is the [signature](signature.md). Use the recipient's configured time zone when available. Free-text and Fleet-only answers omit the option number. A withdrawal shows its status in place of the answer.

The receipt distinguishes recording the answer, transferring it to the asking session and updating the card. Render up to 300 characters of a rework note. Mark shortened notes and keep the link to the exact question for the full text. A linked personal Telegram account proves who submitted the reply. It supplies no agent identity.

## Daily summary

Send one daily summary to the Fleet owner’s private linked inbox at 09:00 in the owner’s configured time zone (2026-12-09 owner decision; visual choice Q-FLT-1397). The coordinator uses the existing daily summary fields and ordering. The compatibility operation is `daily_summary_view`. Read as the recipient, following current access, and use the existing Telegram scheduler, quiet hours, delivery accounting and duplicate-prevention policy. Derive the delivery window from the last acknowledged summary’s read boundary. Include failed tasks only when they failed within that window. Read the current source immediately before sending. Store the delivery evidence in the existing notification outbox (`daily-summary:<YYYY-MM-DD>`).

Each owner-action link opens the exact Fleet question. The overflow count links to the full owner-only queue. Telegram and Home share the same plain-language section content, order, count, links and verification marks. Omit empty sections. Keep “Nothing needs you.” as a single line when the owner-action read confirms zero, alongside any remaining sections. The fully clear message consists of that single line. Use the established HTML escaping boundary and private destination.

If the complete body exceeds Telegram’s text limit, send it as one private document message (`send_document`) with the complete body attached and keep the owner’s next actions and the Fleet link in the caption. A source read failure or interrupted send uses the existing unknown and retry paths.
