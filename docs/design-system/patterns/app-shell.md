# App shell

**Code.** `AppShell`.

**Job.** Gives every page the same three columns (OR-24) under one shell header (OR-43), so the person always knows where they are, what they watch and where the attention is.

**Composition, left to right.**
* *Navigation:* the [navigation rail](../controls/nav-rail.md) of workspace sections (OR-46). Its product logo opens Live. Questions carries the in-focus open count. The pinned sections come first, then all the sections with Live at their head; the current user block ends it. At phone width the bottom bar replaces it (below).
* *Shell header* (OR-43): one row over everything right of the navigation, described below.
* *Control column,* `size-ctl` wide: the catalogue of the current section. See [list and detail](list-detail.md).
* *Work area:* the opened item, or the whole page for a section with no catalogue (Live, History, Atlas).
* *[TooltipLayer](../owner-rules.md):* mounted once.

No bar spans the whole window (OR-24).

**Shell header (OR-43).** One header (`data-ui="shell-header"`) spans the control column and the work area, whatever page is below; the navigation sits beside it, not under it. Left to right:
* the collapse toggle (OR-42), its first item: the navigation's [side-panel](../controls/side-panel.md) toggle;
* the section title (`h1`, the current section's label; `AppShell.title` overrides it): the page's only top heading, so a control column or page has no heading of its own, only its tools (`page-h` without `h1`);
* right after the title, the section's own actions (`ShellActions`), as icon buttons with tooltips (OR-1): Conversations puts New conversation (`plus`) here, so the control column needs no head row for it; a standalone route puts its named return actions here;
* after them, the page's status (`ShellStatus`: its offline marker, a data-age chip), so a page needs no head row for it and nothing moves when it shows (OR-23);
* on the right, the [focus chip](../controls/focus-control.md) (OR-34) with its "N need you outside focus" indicator;
* the search icon (`search`, tooltip "Search ⌘K", `aria-keyshortcuts` Meta+K and Control+K), which opens the [Spotlight palette](../controls/spotlight.md) (OR-31, OR-32) and puts the focus in its field;
* last, after search, the toggles of right [side panels](../controls/side-panel.md) (the session's Context). The header keeps that place on every page, so search never moves when a page brings a toggle.

At phone width (760 px and below) the toggle hides, the section actions, the focus chip and the indicator keep their icons (the indicator its count), and the title gives way first: nothing scrolls sideways.

**Questions and Talk / New.** Questions opens from the rail and the phone More menu. Back and Close restore the saved More menu item after reopening the menu. The history return owns focus for that item because opening Questions removes its original button. Global Talk / New opens the Conversations work area from ordinary workspaces. The shell keeps displaced work panes under the current browser history entry, with their controls inactive until return. The active pane alone supplies shell actions, status and side-panel controls. Viewer-only Live and Wall keep their existing controls.

**Wall mode.** `AppShell.wall` (`data-wall`) hides the navigation, the bottom bar and the shell header, so the page fills the screen: [Live](../pages/live.md) on a TV at `/live?wall`. A viewer (Wall viewer in [people access](../../designs/fleet-people-access.md#wall-viewer)) gets a navigation of Live alone, no focus chip and no search.

**Bottom bar (OR-60).** At phone width a bottom bar of five replaces the rail under the work area (`BottomBar`, `data-ui="bottom-bar"`): Live, Conversations, Questions and Projects as tabs (icon over name, the in-focus counter as a badge), then More (owner, 2026-11-26: as OR-60 says; the tab ids are `barTabs` in the registry). More opens a short menu above it (OR-14) with the Pinned zone when the person turned it on ([nav rail](../controls/nav-rail.md), **Pinned**), History, Lab, Library and System and, under a line, the user block (Logout, versions). The tab of the current section, or More when the current one is in its menu, is marked.


**Dividers (OR-41).** The navigation and the control column each have a drag divider on their right edge (`role=separator`, Left and Right arrows by 16 px, double-click resets). Widths are the `--size-rail` and `--size-ctl` variables on the shell. Limits: navigation 160 to 400 px, control column 280 to 720 px. Until the first settings read answers (at most 1.5 s) the shell is laid out but hidden, so a stored width or a collapsed rail never jumps in (OR-23). The divider's hit zone is 8 px with a pointer, over the rail for the navigation and over the work area's padding for the list (the list ends in buttons). On touch it is 44 px centred on the line, and every control under it (rail items and pins, list rows and their buttons, the collapse toggle) takes the tap first; the line stays 4 px. Widths are person settings (`widths.nav`, `widths.control`; `0` resets), clamped to these limits when read; a drag saves once, at its end, and an arrow key on release; the upper limit also follows the window (a quarter for the navigation, half the split for the list).

**Rules.**
* The shell fills the viewport and does not scroll. Each column has at most one vertical scroller, never nested (OR-25): the rail, the catalogue's virtual list (a short hand-built catalogue scrolls with its column instead), and the work area (or the transcript inside it).
* The shell is the only rule that uses the viewport height. Nothing else uses `100vh` or `100dvh`.
* The navigation collapses to icons by its button; the choice is the person setting `navCollapsed`, so it follows the person to every device. Below 760 px the bottom bar takes its place. It never disappears.
* A click anywhere on a list row opens it (OR-26). The shell handles this once for every row that has a row link, in virtual lists and in key-value lists.
* Routes are stable URLs (`#/tasks/9989` in mockups, real paths in the app; specq F7): the target routes of the [route consolidation map](../../designs/fleet-ia-and-journeys.md#route-consolidation-map), to which every earlier route redirects. A screen opened from another section highlights the section that owns it (OR-57). An unknown path shows the app's not-found page inside the shell. Back restores the list position and selection.
* Every page renders `AppShell`.

**Private transient state.** Access invalidation removes Spotlight results as well as routed/focus data. `AppShell` keeps its non-private geometry, but closes private search content while validation is pending and keys Spotlight by access generation. The palette's kept query, results, highlighted row and recent items ([Spotlight](../controls/spotlight.md)) belong to one access generation: a new generation starts them empty. The caller also clears its shared search-result cache before identity validation.

## Row and form behaviour

OR-26 applies to the entire path from a list to a record and back. Start from the page's existing destination and shared controls. Keep direct navigation for rows that link to another page. Do not add a disclosure to a navigation link.

* **Inspect.** For inline detail, make the whole row a keyboard-operable disclosure with a leading LiveChevron and an accessible expanded state. Click, Enter and Space toggle it. Use the same alignment, selection and behaviour for child rows. Keep one detail area for a selected item. Select a child explicitly. Never select the first child on the reader's behalf.
* **Change view.** Use [Choice](../controls/choice.md) for mutually exclusive views of that area. Avoid stacking independent panels. Omit unavailable views and redundant single choices. Keep context and controls in place as content changes. An existing page with independent lists keeps its specified defaults and preferences.
* **Filter.** A counter or chart that narrows a list applies the same filter as the list itself. Show the selection, the matching count and a way back to the entire set. Clear a selection that falls outside the result. Never introduce a second list for the same records.
* **Act.** Use named actions for commands and links for destinations. An inner control does not also open its row. Keep destructive actions secondary and confirm them according to the owning contract. Use the same editor for creation and editing, with common field order, validation, preview and save semantics. Show immutable context read-only. Quick changes and agent suggestions must preserve the same draft and unrelated edits.
* **Return.** Escape dismisses the innermost active interaction first. Respect field editing and native controls. Restore focus to the invoking control or the nearest surviving row, with the same filters, selection and scroll position. Back and Cancel must not apply changes. Make any risk of losing unsaved edits explicit. Keep keyboard focus visible on narrow screens.

## Person preferences

This interface-wide target covers block visibility, column widths, meaningful toggles, saved views and group disclosures. See [the existing settings operations and fields](../../designs/fleet-people-access.md#limit-history-pool-and-projection) for shipped behavior.

- Read and write durable choices through `person_settings_get` and `person_settings_set`. Reuse `listGroups`, `panels`, `widths` and `views` according to their purpose. Use stable keys namespaced by surface and control or grouping context, independent of translated labels, position and data order.
- Restore the signed-in person's choices across devices. A stored explicit open or closed takes precedence over the default. A missing setting uses the documented default. Discard cached values and pending writes when the account changes.
- Persist deliberate preference changes only. Hover, loading, live refresh, return navigation and opening a deep link never write a preference. Commit a resize when the action completes. A route can supply transient view state for the current visit.
- Patch each preference independently so changes to other keys survive concurrent saves. An explicit reset clears only the selected override and restores its default. Wall mode stays stable and passive, independent of interactive preferences and without preference writes.

Not built: uniform application of this contract across all surfaces, including the [Live defaults and persistence](../pages/live.md#disclosure-defaults).

## Board

**Outside focus.** The indicator opens [Questions outside focus](../controls/focus-control.md).

The shell header is the `Shell header` master on [blocks.bl](../board/blocks.bl): collapse toggle, section title, focus chip and search icon, the Live form of [OR-43](#rules-kept-here).

## Rules kept here

This spec is the one source of these rules (moved here on 2026-11-26; ids are kept, [owner rules](../owner-rules.md#rules-kept-by-a-component-or-a-check) and [principles](../principles.md#rules-kept-elsewhere) list where every rule lives). An `OR` rule keeps the owner's words.

* **OR-24 Three columns.** Catalogue sections (Conversations, Projects, Lab, Library, System) have three columns: navigation (collapses to icons), the control column (the section's catalogue with search, filters and counters) and the work area (the opened item, or the section's page). Live and History are full-width pages right of the navigation; an open session is the conversation with an optional context panel (OR-51). No bar spans the whole window: the product name sits in the navigation, and the area right of it has one shell header (OR-43).
* **OR-25 One scroll per column.** A column has at most one vertical scroller, and it is a plain browser scroller. A scroller never sits inside another one, and the page itself does not scroll. Nothing scrolls sideways (OR-66).
* **OR-26 The whole row opens.** A click anywhere on a list row opens the item. Controls inside the row (pin, checkbox, menu) act on their own. Never make the person aim at the title.
* **OR-43 One shell header.** One header spans the area right of the navigation, above the control column and the work area, whatever page is below. Left to right: the collapse toggle (OR-42) and the section title, the page's only top heading (a column has no heading of its own), then the section's own actions as icons (Conversations: New conversation); on the right the focus chip (OR-34) and the search icon (OR-31). A right-panel toggle goes after search once a right panel exists. At phone width it keeps icons only and never scrolls sideways. Its height contains the full hit targets for the active input mode. On ordinary Live the header holds the section title, the focus chip, Talk / New and the search icon.
* **OR-60 Phone first-class.** At phone width the rail becomes a bottom bar of five: Live, Conversations, Questions, Projects and More. *Target:* a row title keeps at least 60% of the row width; service fields wrap below it or fold.
* **UR-49.** (merged with OR-24) Desktop layouts serve 1280 to 1920 px: catalogue sections in three columns ([OR-24](#rules-kept-here)), Live and History full width right of the navigation. *Check:* Browser: at 1280 and 1920 px, expect the section's columns and no page scroll sideways.
* **UR-71.** (merged with OR-43) The shell header names where the person is with one title ([OR-43](#rules-kept-here)); the title matches the highlighted rail item or names the opened item inside it. *Check:* Browser: compare the `h1` with the rail item that has `aria-current`.
* **UR-86.** (merged with OR-60) At 390 px the rail is a bottom bar of five: Live, Conversations, Questions, Projects, More ([OR-60](#rules-kept-here)). *Check:* Browser: at 390 × 844, expect five items in the bottom bar.
* **UR-89.** (merged with OR-60) A row title keeps at least 60 % of the row width; service fields wrap below or fold ([OR-60](#rules-kept-here)). *Check:* Browser: measure the title's share of the row width.
