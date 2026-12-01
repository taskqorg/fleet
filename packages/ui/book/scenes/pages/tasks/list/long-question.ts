const checks = [
  ['Owning task', 'Read the project and task title. Compare the question heading with the task that owns the exact question. Confirm that the results tab of an adjacent task remains a different entry.'],
  ['Question locator', 'Copy the proposed link into a new browser context. Check that the exact question receives focus and that the browser does not select the latest conversation message as the starting point.'],
  ['Scoped fallback', 'Open the same section with a missing fixture key. Record which scope is visible and where focus lands. Leave inaccessible conversations and their contents outside the fixture.'],
  ['Displayed conversation', 'Read the selected message and its conversation label. Compare that label with the recipient shown beside an unsent draft, including the case where the active task feed contains more than one conversation.'],
  ['Recipient confirmation', 'Type a short draft and simulate a recipient update. Verify that the draft remains intact and the send action stays blocked until the named destination has been confirmed.'],
  ['Linked evidence', 'Read the attachment label and distinguish its owner from this question. The example image is available for a viewing exercise. Record the actual offered result separately from that example.'],
  ['Preview', 'Read the compact attachment reference before opening it. Exercise keyboard focus or a phone-width pointer interaction. Verify that a small preview leaves the answer and reading position available.'],
  ['Fullscreen', 'Open the attachment explicitly and use the viewer controls to fit and enlarge it. Close the viewer and compare the focused control and the nested scroll offset with the values before opening.'],
  ['Read-only viewer', 'Choose the viewer fixture and check the reason shown beside the question. Review the attachment as a reader and follow the same return path through the owning task.'],
  ['Eligible reviewer', 'Review the evidence as the eligible fixture. Find both answer choices after the attachment. Treat their presence as evidence of reachability and leave the answer untouched.'],
  ['Withdrawn offer', 'Read the withdrawn state and check what happens to the previous action choices. Preserve the question heading and evidence when the offer status changes.'],
  ['Recorded answer', 'Read the answered state and identify its actor and time. Keep the sample answer provenance separate from any real decision on the owning task.'],
  ['Scroll sequence', 'Read through the question to the attachment and then to its actions. Record the viewport, focused element, nested scroll position and whether each destination is fully visible.'],
  ['Back and refresh', 'Visit the attachment from the question, then return using the browser history. Reload the shared URL separately to check its canonical task entry without a warm browsing instance.'],
  ['Final review', 'Record the exact route, actor fixture and input method with each observation. Use the direct locator and retain the distinction between layout measurements and application authority.'],
] as const;

export const longQuestion = [
  'Can the reviewer reach the attachment and both decision actions on this long acceptance question?',
  'This private scroll fixture uses sample text and an illustrative attachment. It does not describe a live acceptance decision.',
  ...checks.map(([label, instruction]) => `### ${label}\n\n${instruction}`),
].join('\n\n');

export const longAttachment = [
  'Scroll evidence worksheet. The image after these notes is a simulation.',
  ...checks.map(([label, instruction]) => `#### ${label}\n\nRecord the first visible row and complete the following check. ${instruction} Record the final visible row before proceeding.`),
].join('\n\n');

// An independent question on the navigation-research task. The retained image stays owned by T-FLT-8159.
export const linkedReview = {
  code: 'Q-FLT-8181',
  title: 'Review the linked-content return',
  prompt: 'Is the linked-content walkthrough ready for the next design review?',
  path: '/projects/FLT/tasks/T-FLT-8137?question=Q-FLT-8181',
  recipient: 'Fleet task reviewer',
  choices: ['Ready for review', 'Request another pass'],
  summary: 'Review the navigation evidence and its image attachment before handing the walkthrough to the next reviewer.',
};

export const linkedReviewBody = `The navigation research task has a draft walkthrough for reading a result from a conversation, a project task and a question. Before handing it to the next reviewer, decide whether the evidence tells a coherent story when each entry starts where an operator actually works.

### Start with the filtered conversation

Use the Conversations list for the primary journey. Filter for Research conversation and open the matching session. The message that links the retained image appears below the early discussion about recipients. The session header and the destination displayed beside the composer can name different conversations. Record them as separate facts and keep the composer untouched.

### Read the result in context

Open the referenced image from the selected message. The result detail should identify Fleet and the task that owns the artifact. The launcher should identify the selected conversation message. Someone arriving at the same result for the first time should see its owner without a claimed launcher.

### Return to the working list

Close the result and verify that the same message is still selected. The original Open result control should receive focus and the work area should remain at the same vertical position. Then close the conversation. Compare the returned search text, selected row and visible list with the ones before opening the conversation.

### Check the ownership hop

Follow the owning Task from the result detail and read the task title. Close from the task back to the result. The selected result and previous launcher should still be visible. Look for focus on the same owner link so a keyboard user can continue the result review without starting from the top.

### Read before deciding

The attached record describes what was seen in the rehearsal and where it is still limited. The screenshot is an illustrative result from T-FLT-8159. This review itself belongs to T-FLT-8137. The short acceptance question on the same task concerns a separate offered Markdown report.

### What to record

Choose Ready for review if the scoped return evidence is clear enough for comparison. Choose Request another pass if a route loses its parent, the attachment cannot be read at phone width or the evidence is ambiguous about which object owns the image. A reader can inspect the same record without either choice.`;

export const linkedReviewEvidence = `### Evidence packet

This packet documents the linked-content design rehearsal. The route checks use a synthetic record and an illustrative image. They do not establish which production actions a reviewer can perform.

### Conversation readback

The list filter narrows the visible tasks to navigation research. After opening its conversation, the transcript shows the selected message separately from earlier discussion. The image result is inspected in Projects. It remains linked from the message so Close can recover that reading position.

### Project readback

Fleet Tasks also links to the image owner. The Task Details entry for this review is separate from the artifact owner. The retained image keeps its existing filename. The result's title and source labels therefore answer different questions.

### Phone view

Begin on the real conversation and task entries. The focused message may be well below the header. Once the attachment is open, begin with Fit to orient yourself and use Actual size or one zoom step to inspect its wording. The important return is the position of the attachment link inside the question, including any scroll needed to bring the end of the packet into view.

### Desktop view

The desktop pane may fit the short conversation without scrolling. The long review still needs enough content to test a nonzero position. Keep the same source and destination when repeating the viewer exercise in light and dark.

### Handoff note

Record the exact question, result, viewport and entry used. Identify any missing ordinary route as a gap and use direct fixture evidence only for behavior it actually demonstrates. This packet finishes at the image reference below.`;
