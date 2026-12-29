# Results (operator)

**Preview sources:** [scene directory](../../../packages/ui/book/scenes/pages/results/list). Existing mockups are reference fixtures.

**Target home.** The Results facet of a project: `/projects/<code>/results` ([projects](projects.md#target)); `/results` redirects there. The list and viewer below keep their rules inside the facet.

**Mockup routes:** `#/results` in [mockups.html](mockups.html). Every page renders [app-shell](../patterns/app-shell.md) with the [nav rail](../controls/nav-rail.md).

**Purpose.** Find results by project, task, type and time, and open them in the right viewer.

**Layout.** [List and detail](../patterns/list-detail.md): a [virtual list](../controls/data-list.md) of results on the left: copy [state icon](../controls/state-badge.md) first (OR-22), then the result's summary when its `output.json` carries one (`summary`, such as `KATARZYNA NOWAK · 5 files · 1 unreadable`), else its name, with task ID, project, size, the [work facts](../controls/work-facts.md) (the attempts of the result's task from two, `taskAttempts`, against the page's median; the agent of the run that made it, `harness`) and the Created age last ([OR-64](../owner-rules.md)). The type is read from the file name, so there is no Type column (OR-17) and the [result viewer shell](../controls/result-viewer.md) on the right.

The list and its counts exclude lifecycle receipts, including older receipts stored as ordinary artifacts. A title uses the result summary when present, then a readable filename, then the result code or “Result”. A structured result with a summary shows the payload under Details. A direct link to a diagnostic receipt also keeps its payload under Details.

| Inventory item | Shown by |
|---|---|
| Find results by project, task, type and time | List; the [list view](../patterns/list-view.md) [filter bar](../controls/filter-bar.md) applies (type, project, time) |
| Open in the right viewer, compare versions, annotate | Viewer shell: tabs View, Checks, Versions; Compare icon |
| Copy state per location | Copy state icon in the list; copy badges in the viewer head; unavailable explains the last copy and offers "Notify when online" |
| Share with an email | Share icon in the viewer head |

**Stub.** The viewer body in the mockup is a placeholder; real viewers are specified in [result viewer](../controls/result-viewer.md).

The Producing run link opens the exact retained run at `/executions/<id>`. Back and Close return to the original result. Missing or denied run records keep their return actions visible.

Opening Producing run shows [who acted](../../contracts/signature.md), its recorded failure classification and the [host pressure disclosure](hosts.md) when measurements establish an overlap.
