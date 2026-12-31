# Managed browser access

Project browser grants, readiness, secret handling, private scenes, and DAM production verification. These rules extend the [Fleet contract](../../fleet.md).

## Browser runtime

- Project-browser production access uses an exact HTTPS origin and scoped secret headers. The coordinator manages
  Fleet's site-agents credentials. Other projects use host-local or coordinator bindings under the project and host
  grant. Credentials travel only by private IPC and authenticated host channel. Preview grants are separate.
  Hosts probe readiness before launch, including Fleet navigation and identity. Generic file probes stay on-origin
  and refuse redirects. Launch waits for Chromium's complete endpoint. Readiness findings distinguish startup
  failures. Browser errors give redacted reasons and next actions. Refusals preserve healthy pages. Never replay
  uncertain operations. A browser that does not start in time is `launch-failed`, never `navigation-timeout`. On
  macOS and Linux, readiness also opens the browser the way a Claude run does, through its
  [shell prefix](../designs/fleet-code-mode.md). On Linux, ACP runs (`antigravity`, `acp`) sit inside the
  install-path `bwrap` guard where Ubuntu's AppArmor refuses Chromium's user-namespace sandbox, so their unguarded
  `run-worker` MCP owner launches the hash-verified owned Chromium under the same generation, flag and peer-lifetime
  fence without weakening `bwrap` or Chromium's sandbox. Fence loss closes the browser. See [coding execution](../configuration.md#coding-execution).
- On Linux hosts configured for heavy-command admission, Codex allows 90 minutes for a
  `project-browser` tool call, including the admission wait and the operation. The same call waits
  on the original ticket. The adapter pauses its operation clock while awaiting Chromium admission
  and resumes its remaining operation budget after the grant. The 90-minute ceiling belongs to
  Codex. The queue itself has no fixed wait deadline for a live caller. Claude and ACP retain
  their own tool deadlines.
- Existing launch probes and browser calls may report a fixed spawn error code, exit status or signal before the
  browser endpoint is ready. They never report executable paths, error text or Chromium stderr. Readiness keeps
  the existing background target probes and execution checks, with no extra browser starts per account.
  If the production check fails on the run-style launch, the executor logs the same safe detail it reports in
  the host Problem. That detail names the failed setup or MCP step and includes an observed process status or
  a fixed browser launch reason when available.
- The background production check keeps its Chrome ticket for each existing probe until admission, a terminal
  admission result or cancellation. Each probe starts its existing operation timeout after admission and verifies
  current production access and the sampled runtime before starting. A pending or interrupted admission conveys
  no browser result. The run-style check precedes the production identity check, so readiness uses the credential
  fetched for the final admitted probe. Access shows the host diagnostic reason for unverified or failed checks.
  The freshness window starts with the first admitted probe and applies to the same runtime during refresh. A timeout after admission and a failed identity check remain failures.
- An explicit project readiness command for declared web access and applicable coding browser requirements waits for
  a shared local Playwright launch check. The existing checkout, account, instruction, tool and forge checks still
  apply. The launch check opens a blank page in a temporary profile without project credentials. Per-target
  authorization and identity evidence remain separate. The executor retains the accepted command and original
  deadline in its journal. It runs cancellable read-only preparation outside the command loop and repeats it under the
  same deadline after restart. An explicit command can share a runtime attempt that completes after its acceptance.
  Previously completed observations cannot satisfy that command. The command loop records one terminal result.
  An expired wait or failed launch gives a fixed failure reason.
- Managed production authority retrieval and generation checks require the executor executable under the
  registered execution and generation guardian, with matching process identities and owner UID. Only the
  adapter's report of a loaded page comes from the configured Node executable. A stale production grant fails
  closed.
- On ordinary granted pages, `navigate`, `evaluate`, `click`, `fill`, `press` and `drag`
  return the redacted `result`, `url` and `title`. Actions without a return value use `null`
  for `result`. The browser collects and returns rendered body `text` for these actions only
  when `includeText` is explicitly `true`. The dedicated `read` operation still returns rendered
  page text. DAM production calls follow the fixed-result contract below.
  `click` and `fill` answer `target-not-found` after five seconds when the selector matches nothing. The page stays
  open: read it, then wait or correct the selector.
- Fleet executions with browser access can opt into `request_outcomes` for one exact granted origin.
  Use `{"action":"start","origin":"<granted origin>"}` before opening the browser, then
  `{"action":"read"}` to drain completed observations. Close the browser to end capture and clear
  the buffer. Private scenes and other projects do not expose this diagnostic.
  It observes document navigation and same-origin Fetch/XHR from the main frame. Each outcome contains
  a normalized operation, an ephemeral request ID, UTC request start, elapsed milliseconds, and the
  latest observed navigation request start. Chromium reports a completed response, error, or
  cancellation. An observed HTTP status is included when available, even if the body later fails.
  A redirect completes one response and starts a separate request. Navigation timing describes the
  network request, not the document commit. The in-memory buffer reports incomplete and omitted counts.
  The diagnostic retains no raw URL, headers, cookies, body, browser identity, or network error text.
- On supported same-origin requests, the initial Fetch/XHR hop can carry an app-supplied W3C trace
  ID. The outcome exposes that validated ID as `traceId` alongside the collector's ephemeral
  `requestId`. A redirect hop starts a distinct outcome and does not reuse the app trace ID.
  On Fleet production, the adapter can still use its ephemeral request ID as the W3C trace ID for
  registered reads and the app-shell and UI release reads without an existing trace header.
  The adapter adds no header to mutations, redirected requests, or previews. Look up the ID in
  `telemetry_trace` for an [arrival check](../designs/fleet-telemetry.md#3-trace-context) or a
  completed server span. A missing observation leaves arrival unknown.
- `emulate` takes `viewport` `desktop` (1440x900), `mobile` (390x844), `nav-open` (1176x506) or `2k` (2560x1440),
  all CSS pixels at device scale 1, and `colorScheme`. Any other value or extra argument, including `zoom`, is refused
  before dispatch and leaves the page open. `capture_matrix` frames stay desktop/mobile.
  The viewport, `colorScheme` and reduced motion are session state: they apply to the next page and are reapplied
  whenever the page or browser context is replaced, including a first navigation to a granted production URL after
  `emulate` and every preview/production switch. Only the `close` tool clears them.
- For fdesign, use this matrix when recording the replay environment.

  | Path | Viewport | Page zoom evidence |
  |---|---|---|
  | Managed `emulate` | `desktop` 1440×900, `mobile` 390×844, `nav-open` 1176×506, `2k` 2560×1440 | Viewport measurements at device scale 1 |
  | Managed `zoom` on the [read-only Fleet target](#live-page-zoom) of a host with the replay unit | The unit's 1440×900 window, or a size set by `emulate` | Full Chrome loads the live site at 100%, 125%, 200% and 100% again |
  | Any other managed `zoom` | Leaves the current viewport and page open | 100 (reset), 125 and 200 return `unsupported` with `page-zoom-runtime-unqualified` |
  | Isolated Linux CI with pinned full Chrome for Testing | Desktop at the same device-independent size | Managed `zoom` configures a fresh profile at 100%, 125% or 200%. Measure after navigation. Host and installed tool behavior require separate qualification. |
  | [`zoom_replay`](#private-zoom-replay) on a host with the replay unit | `desktop`, `mobile`, `nav-open`, `2k` window sizes | Full Chrome measures 100, 125, 200 and 100 again for one or two local builds |

  Record a required 1440×1040 replay as a viewport gap. The desktop preset is 140 CSS px shorter.
  Record effective CSS width and height, device-pixel ratio and visual viewport scale for each zoom measurement.
  CSS zoom, device-scale emulation and pinch cannot supply page zoom evidence.
- The [Linux CI workflow](../../.github/workflows/managed-browser.yml) stages the digest-pinned full Chrome
  candidate with `fleet-update stage-candidate` and runs it through the adapter launcher on a loopback-only fixture.
  In this fixture, call `zoom` before `emulate` or `navigate`. The adapter writes Chromium's native zoom preference
  in its own temporary profile. A configured response precedes measurement. Once a browser is open, a zoom call
  is refused before changing the page. Explicitly close between levels. Close discards the profile and restores
  the default of 100%. Use `zoom` at 100% to discard a staged value before launch.
  The [PDS18 AppArmor profile](../../deploy/infrastructure/fleet-browser-chrome.apparmor) covers the release-store
  shell and a legacy Chrome path. Before a full Chrome host qualification, an administrator must load a profile
  matching the exact staged full Chrome executable, retaining Chromium's user-namespace sandbox. The qualification
  uses the original launch flags, scoped origins and temporary profile. The release keeps its shell pin while
  full Chrome is unqualified on managed hosts. The [Design verifier](../../deploy/design-verifier/README.md)
  uses its own shell renderer.
- The same workflow has two fixed candidate scenarios from `main`. The runner selects a fixed commit
  and a fixed test for each scenario. If the pull request head has changed, it stops before building. It
  builds and runs the verified source in an isolated
  Linux process tree with loopback only. The job uses synthetic fixtures and records the checkout, browser
  pin, measured state and cleanup in its artifact. A trigger cannot provide a commit, script, URL or data.
  Manual dispatch is available until a separately reviewed `main` change adds the T1945 request marker.
  The marker contains only the batch name, its exact prior `main` commit and its one GitHub run number.
  Its first addition admits both scenarios serially on standard public Linux runners. Later edits,
  unrelated pushes, pull requests and job reruns cannot activate the fixed scenarios. An earlier possible
  manual dispatch or an unavailable GitHub run census stops the automatic path before either scenario.
  Run 80 has one recovery path through a separate reviewed change that adds only
  `.github/ci-requests/t1945-browser-recovery80.json`. The recovery marker uses batch
  `T-FLT-1945-recovery80`, the exact prior main commit and the recovery run number. The original marker
  must retain its run-80 contents. GitHub must report only the original failed push run and the current
  first-attempt push, with both original scenario jobs failed at the scenario step and both reviewed
  proof artifacts present with their pinned digests. The recovery marker is a regular non-executable
  file. Before merging, the activation reviewer checks the original failure logs and artifact contents.
  The recovery jobs record the recovery batch in their proof.
  Run 82 has one selector recovery path through a separate reviewed change that adds only
  `.github/ci-requests/t1945-browser-selectors82.json`. The marker uses batch
  `T-FLT-1945-selectors82`, the exact prior main commit and the new run number. Both earlier markers
  retain their original contents. The prior main tree must contain the reviewed versions of both
  repaired drivers. GitHub must report runs 80 and 82 as failed first-attempt pushes and exactly one
  new first-attempt push. Both run-82 jobs must have failed at the scenario step and both reviewed
  proof artifacts must remain available with their pinned digests. The activation reviewer checks the
  logs and originals before merging the regular non-executable marker. The jobs record the selector
  recovery batch in their proof. The two scenarios stay on their pinned product candidates.
  The operator checks for pending or uncertain manual requests before merging the marker. While the marker
  is present, the automatic batch owns these two checks. The ordinary adapter fixture keeps its existing
  dispatch path.
  Each fixed scenario gets a private short `TMPDIR` directly under the resolved runner scratch volume.
  Atlas keeps the existing disk and free-space checks in `check-scratch.sh`. Before the build and browser
  launch, the unprivileged scenario user records the resolved path and socket length in bytes, then
  binds a Chrome-shaped Unix socket at the scenario's nesting depth. On exit, the runner verifies
  removal of the private directory and unloads its temporary AppArmor profile.
  - `questions-native-return` uses the candidate's managed adapter. It measures native 100%, 125%, 200%
    and a fresh default window, including original-image return, focus, scroll, crop and draft at the
    enlarged levels. The comparison and its images are synthetic.
  - `atlas-fixed-view` uses that full Chrome build with the scratch PostgreSQL fixture and the candidate's
    real coordinator. It checks Atlas in fixed and Latest modes, data refresh, reload, and scope isolation.
  These observations apply to the stated candidate and fixture. Installed site, release admission, production
  grants and a design owner's selected originals require their own evidence.
- <a id="live-page-zoom"></a>Live page zoom: `zoom` then `navigate` on the granted production site, one level at a time, `close` between levels.
  - **Qualification.** The grant is managed and read-only (the Fleet verification target with identity `site-agents`),
    and the host has the replay unit's socket. Without either, `zoom` answers `unsupported`. A unit that is silent,
    fails to start Chrome, sees a network besides loopback or reaches the host's loopback fails the `navigate` as
    `launch-failed`; no other browser takes its place.
  - **Route.** The same adapter serves the page: grant headers, request interception, the write ban, the generation
    check, redaction and captures. Only Chrome differs: the unit starts the pinned full Chrome with its sandbox, its
    own temporary profile and Chromium's native zoom preference. It has no network. The adapter relays its DevTools
    connection and its traffic to the one granted origin over the unit's socket, and dials that origin only, whatever
    Chrome asks for. TLS runs from Chrome to the site. The grant's headers reach Chrome over DevTools, as they do for
    the release shell.
  - **Ends.** `close`, a revoked grant, a failed call or the unit's 300 s limit cut the socket. The unit then kills
    Chrome's process group and removes the profile; its private `/tmp` goes with it.
  - **Limits.** While zoom is set, previews, private scenes and `capture_matrix` are refused as
    `zoom-production-only`. `screenshot` `{}` returns the window at 125% and 200%; `selector` and `full` answer
    `impossible` with `page-zoom`. In the private network `navigator.onLine` is `false`, so an app that reads it
    shows offline until a request succeeds. Hosts without the unit stay unsupported.
  - Measure `innerWidth`, `devicePixelRatio` and `visualViewport.scale` after `navigate`; the second 100% must equal
    the first. Replay frames and loopback fixtures are not live evidence.
- <a id="private-zoom-replay"></a>`zoom_replay` gives real page zoom for local builds. It is offered to a run with a loopback preview grant
  on a Linux host where an administrator installed the [socket](../../deploy/infrastructure/fleet-browser-zoom-replay.socket)
  and [service](../../deploy/infrastructure/fleet-browser-zoom-replay@.service), staged full Chrome for Testing under
  `<releases>/tools/chromium-full/<sha256>/` and loaded its [AppArmor profile](../../deploy/infrastructure/fleet-browser-chrome-full.apparmor).
  Full Chrome runs nowhere else on a managed host. Each request gets a new unit with `PrivateNetwork=yes`, no home folders and Chromium's sandbox.
  Playwright answers every page request from the builds in memory, so nothing listens or connects.
  With [host admission](execution-and-dispatch.md#heavy-command-admission) enabled, the unit waits for the ticket's cgroup record before creating the profile. An open page keeps its own reservation during replay. When the replay's admission wait expires with that page open, the caller can close the page and try again.
  - `builds` names one or two folders under the run's `$TMPDIR`, each with `index.html`. Links, special files and
    folders elsewhere are refused before a request is sent. `path`, `viewport`, `colorScheme` and `waitFor`
    (a selector to wait for) apply to both builds. The browser clock zone is UTC.
  - `replay.json` in a build holds recorded answers: `{"replies":[{"path","request"?,"status"?,"contentType"?,"body"}]}`.
    `request` matches the whole JSON body. It is data only; no script of the run executes outside the page.
    A path without an extension outside `/api/` falls back to `index.html`. WebSockets and service workers are off.
    Unanswered requests get 503 and come back in `misses`.
  - Each frame reports CSS width and height, device pixel ratio, visual viewport scale, scroll and client width,
    and the path of its PNG for `artifact_save`. `reset` compares the two 100% frames' measurements.
  - The adapter returns no frame unless the unit saw only loopback, could not reach a listener the adapter opened
    on the host's loopback, and ran in another network namespace.
  - A passive replay opens no production page and takes no clicks. The same unit serves [live page zoom](#live-page-zoom).
    `config/tool-pins.json` is unchanged.
  - The optional `profile: "questions-f3-v1"` takes exactly two distinct build folders in reference, candidate order.
    The profile fixes the synthetic Questions route, desktop, dark, UTC, reduced motion, and fresh profiles at
    100%, 125%, 200%, and 100%. Additional arguments are refused. Close the ordinary page first. The adapter
    validates the inputs before connecting and requires a `chrome-zoom` ticket bound to this profile. After the
    host owner commits the unit's launch identity to the admission journal, the coordinator issues one short-lived
    signed receipt for that live ticket and round. The Go worker verifies the receipt against its own fresh
    challenge, PID, birth, cgroup and exact request bytes before starting the interactive browser. Disconnect
    and cancellation use the ticket's existing unit and private directory cleanup.
  - Provision the dedicated hex Ed25519 seed only as the coordinator's protected
    `questions-zoom-signing-seed` service credential on its read-only systemd credential mount. Verify that
    gateway, access guard and other processes sharing the Fleet UID cannot read it through the filesystem or
    process inspection. Shared environment files and backups cannot hold the credential. Supply the matching
    hex public key through the native release workflow's `FLEET_QUESTIONS_ZOOM_PUBLIC_KEY` repository variable.
    The release uses the same value for the signed Linux executor build and its pacing digest.
    The worker checks the signed expiry and caps acceptance by the elapsed time since it issued its challenge.
    Missing or invalid credentials or verifier refuse interactive launches. To rotate, drain Questions replays,
    provision the replacement credential and install a new matching signed native release before resuming.
    This key authorizes only `questions-f3-v1`. Passive replay uses its existing admission protocol.
  - Both folders carry a byte-identical `questions-fixture.json` with the fixed route, clock and recorded
    `responses`, and a `questions-pictures.json` with the reference and candidate PNG SHA-256 values and
    `referenceTitle` (the selected source's heading before the version separator). Their
    hashes and the build hashes are in the result. The fixed Questions audit uses the fixture's detail
    `questions_list` reply for comparison labels, version, interval, counts and artifact identity. The reference
    proves these comparison values through DOM and embedded image bytes, with the retained source checked
    separately. The candidate additionally proves consumption of exact offline replies. Its `replay.json`
    entries identify an allowed method, exact path and normalized JSON request body (null for GET), successful
    status, content type and body. Frame metadata can use typed result references. A stream reply with a cursor
    matches the complete recorded request target, including its cursor. These records are memory-only with
    no upstream. The reference retains its
    restrictive CSP and its in-page fixture audit. The candidate uses the fixed same-origin fixture policy.
  - The fixed actions expand the comparison, fill an unsent draft, zoom the image, select a side by trusted touch
    when the control is visible, and check image identity, focus, scroll, crop and draft through original-image
    return and collapse/reopen at 125% and 200%. The report retains native dimensions, visible text geometry,
    trusted touch observations and original PNGs with digests. A reviewer reads the frames for readability.
    The reset checks the initial and final 100% frames. The profile records allowlisted operation names, counts
    and hashes, with no raw request or response bodies. Unexpected traffic, navigation, downloads, popups,
    ambiguous controls, unproven data or state, and any CSP violation leave the overall result negative.
    The reference heading and group are checked separately. The candidate's complete scene is checked before
    both arms hash the matching group and other normalized field readbacks. The CSP observer is installed before navigation
    and must be readable in the main document's isolated world on every sample.
    Retained frames and successful interaction steps remain usable as partial observations. Synthetic checks do
    not qualify the selected product pair or the separate Atlas transfer.
- `tap` takes a unique CSS selector in the main document. It dispatches one Chromium touch gesture and
  returns the observed `pointerType` and `isTrusted` for the target's pointer down and up. Both events
  must be trusted touch events. The adapter restores its input emulation after the tap. Record the app
  effect separately. A navigation that destroys the observation before readback leaves the evidence unknown.
- `open_tab` takes a unique CSS selector for a same-origin link in the main document. It opens the
  link's destination in a new Chromium tab, like the browser's Open Link in New Tab command.
  Only the exact blank tab created by the adapter is admitted. Before navigating, the adapter
  installs request interception and applies session emulation. The first request must be for the
  link's document before the adapter allows other same-origin requests. The document must load
  successfully at the link's URL. It may then update its address within the same origin through
  the History API. The result reports the tab's current URL.
  Other popups remain blocked. `return_tab` closes the extra tab and activates the same original document.
  Use `evaluate` before opening and after returning to compare the original route, document focus,
  focused control, page and pane scroll positions, and the card state. Record the destination and each
  comparison separately. Tabs are unavailable in private scenes and DAM production. `close` removes
  the whole browser session, including an open extra tab.
- Fleet's official designer can open a private scene built in its checkout through the managed browser without
  listening on a port. The executor verifies the run-scoped recipe and HTML. It opens a fresh credential-free
  Chromium process with OS network denial and serves only that document through browser interception.
  See [scene capture](../../packages/ui/book/README.md#capture).
- `screenshot` captures PNGs on a granted loopback preview, private scene, or opted-in HTTPS site under the
  existing scope, grant, and project boundaries.
  - `{}` captures the current viewport as one PNG. `{selector}` captures a unique simple element as one PNG
    using Playwright's element screenshot; use it only for elements that fit without internal scrolling or
    sticky-chrome clipping. Both keep their flat `{path, width, height, ...}` reply.
  - Optional `full: true` captures a unique target (a block or a vertical scrollport itself) or, without
    `selector`, the document. On an ordinary scrolling document, `{full: true}` uses full-page capture; when
    content scrolls inside an inner container (such as `.work-route` on Live), pass that scrollport's
    `selector` explicitly (without it, `{full: true}` reports `partial` with `reason: "inner-scrollport"`).
  - For a block target that fits in one unobstructed scrollport window, the adapter positions it once from top
    to bottom clear of sticky/fixed top and bottom chrome and captures one original PNG clipped to the target.
  - When a block or vertical scrollport is taller than one unobstructed window, the adapter captures a bounded
    ordered sequence (up to 12 frames) of original PNGs with vertical overlap, per-frame CSS clip coordinates,
    scroll offsets, covered content range, and dimensions. Every frame is clipped to the target (no pixels
    outside the target) and keeps the same protected PNG marker and per-frame `browser-capture` observation
    receipt on opted-in sites.
  - A hit-tested element that draws nothing, such as a resize handle's grab area, is not `occluded`. It must
    be a plain empty `div` or `span` outside the top layer, without an open shadow root or its own `content`, and it and its
    `::before`/`::after` (absent, or with empty content) must have no background, border, shadow, outline,
    filter, backdrop filter, reflection, native appearance, list marker, scrollbar or resizer. The check then
    reads the next element under that point. Anything not proven so, a hovered or focused handle that paints
    included, stays `occluded`. A closed shadow root on such a box is not detected.
  - The reply reports `status` (`complete` or `partial`) and `complete` (boolean), with a fixed `reason` when
    `partial` (`frame-limit`, `unstable-geometry`, `occluded`, `virtualized`, `horizontal-clip`,
    `scroll-stalled`, `coverage-gap`, or `inner-scrollport`). Completeness is never claimed without proven
    contiguous coverage and stable geometry.
  - Full capture never changes CSS, page zoom, or scale, performs no clicks, and does not stitch images. It
    restores the original scroll positions and focused element on exit and stops immediately if the main frame
    navigates or leaves scope.
  - Optional `{singlePage: true, scrollport}` (both, and nothing else) is for an app page that scrolls inside one
    container, such as `.work-route:not([inert])` on Live. It returns one native PNG of the whole window, shell
    included once, with no stitching, clicks, or CSS or DOM changes. For this capture only, the adapter grows the
    window height until the unique scrollport has nothing left to scroll (same width, zoom and theme), waits for
    stable geometry within 8 s, takes the picture, and restores window size, scroll and focus, also on failure.
    A navigation aborts the call; the window size is still restored.
  - Its reply has `status` `complete`, `partial` (one PNG, not proven whole: `virtualized`, `nested-scroll`,
    `horizontal-clip`, `clipped`, `occluded`, `unstable-geometry`) or `impossible` (no PNG: `size-limit` above
    10000 px height or 16 million px area, `unstable-geometry`, `not-a-scrollport`, `page-zoom`) with a hint to use
    `full: true`. `viewport.original` and `viewport.captured`, plus `content.before`, `content.after` and
    `widthChanged`, record the change. The picture is `evidence: tall-viewport`: it does not prove reflow at the
    usual window size. Scroll areas inside frames or shadow roots are not looked for. The origin, grant, protected
    PNG and capture receipt rules are those of any screenshot; `capture_matrix` does not accept it.
- Fleet Lab can opt into `capture_matrix` on granted loopback previews. Each ordered frame specifies its URL,
  desktop or mobile viewport, color scheme, page assertion, and viewport or selector PNG capture (`{}` or
  `{selector}` only; `full` is refused so matrix semantics stay unchanged). The adapter
  captures only after the assertion returns `true` and returns frame status and any PNG path. It stops at the
  first unsuccessful frame. An adapter restart in the same execution can reuse the contiguous completed
  prefix for the same candidate SHA, fixture data digest, and ordered frame recipe. The caller pins the served
  candidate and fixture bytes and confirms their identity in the frame assertions. A fresh execution starts
  its own matrix. Review of originals and interaction verification still follow
  the [design-first UI skill](../../config/skills/design-first-ui/SKILL.md#lab-capture-matrix).
- The DAM project grant for `https://revilio.com` applies the
  [DAM verification contract](https://gitlab.ufobe.com/gradus/dam/-/blob/d0ea9ef91e4480c7063de4e6cb26a0ac7499d914/deploy/README.md#agent-verification)
  to browser tool calls. Production results contain only fixed boolean or aggregate checks. Only
  approved top-level GET routes receive authority. Same-origin script and stylesheet requests
  carry no authority. Media, downloads and other requests are denied, including across redirects.
  On the exact `https://revilio.com/site/verification` page, `assert` with
  `{"check":"verificationMarker"}` returns only `{"verified":true}` or `{"verified":false}`
  for a completed check. It makes a fixed authenticated GET through the adapter's private
  request path, refuses redirects and requires HTTP 200 with the exact `text/plain` bytes
  `dam-agents`. The adapter stops reading at the first mismatch or excess byte.

### Private preview replay

The private preview method uses the existing private network unit on an eligible Fleet host. The runner opens each scene in a fresh credential-free browser context. A recipe can set desktop or mobile size, click a CSS target, check visibility, compare exact text or an ARIA or data attribute, and capture the viewport. A failed step ends the batch with its scene and position and retains the completed frames. Fleet verifies returned PNG digests before handing the originals to artifact transfer. See the [Hub invocation](external-agents.md#private-preview-replay).

The job requests the private zoom unit's existing `chrome-zoom` reservation through its worker owner before connecting to the unit. It retains the reservation through the unit connection and uses the same launch and cleanup journal as managed zoom replay. A missing owner binding refuses the job before opening the unit.

- Each submission names the same project and task, an immutable preview input, and a declarative browser recipe. Fleet checks current caller and input access. The same request ID and inputs return the original run. Reusing the ID with different inputs conflicts. A new revision starts on the same task with independent browser state and preserves earlier results.
- Fleet admits replay through its existing execution and host placement. The recipe can check readiness, identity, visibility and exact state, select an option, open a detail, verify both returns, and capture desktop and mobile views for three scenes. Fleet runs the allowed actions inside the credential-free private-scene boundary. Inputs confer no command, host path, network, site, or general browser access.
- The worker saves each completed PNG and updates the ordered stage report as the browser sends results. Cancelling the task stops its preview run and retains the results the worker has saved. The report binds the input revision, recipe and frame hashes to the run and records observed action results and stage errors. Only a terminal complete report certifies success. On terminal settlement, Fleet closes the browser and releases the execution slot and its scratch state, retaining the result and diagnostic artifacts.
- Measure from the request through the agent's inspected comparison, including queue time and artifact reads. Retain separate timings for cold and busy runs. Compare the batch with the equivalent step-by-step run on matching data and state.

## Site access grants

- A restricted-role check uses a separately declared, explicitly selected `verify_read_only` target
  with an owner-granted test principal and a fresh managed browser. Read `project_context.siteAccess.targets`
  first. Check the exact target's scope, mapped role, `authKind` and readiness state. An anonymous target,
  an operator target or a target without a current `ready` observation is unavailable for this check.
  Then require `project_context.siteAccess.forCaller` in the selected run to name that target and report
  `availability: "available"`. Verify the identity and effective role
  first, then an allowed read and the site's genuine denial on a restricted surface. Keep the report to
  non-sensitive status and state. An absent target, grant, matching identity or role is `unavailable`.
  Use the existing site-target readiness and grant route for separate provisioning. A local 404 or
  substituted response does not prove a restricted role. Close the browser when finished.

- R-PROJECT-SITE-ACCESS. Project settings declare agent site-access intent by exact HTTPS origin, role and scope.
  An independent owner grant binds the intended principal and probe to private credentials. Live access requires that
  grant, the run's director and role, task access, and a verified host. Preview access is independent.
  Setup reads current evidence without starting jobs. An explicit non-web project has no site-access attention.
  Setup findings are advisory. Tasks that require live verification still prove the requested scenario.
  See [Agent Site Access](../designs/fleet-project-access.md#agent-site-access).
- Screenshot access is off by default for HTTPS. Only the project setting `agentSiteAccess.screenshots` opens it, for
  one target of that project. No project has an opt-in in the code.
  Only a Fleet administrator who is signed in as a person can change `agentSiteAccess.screenshots` with
  `project_update`; an agent and a machine login such as `site-agents` cannot. Set `targetId` to a declared target, or in project `fleet` to the built-in `web`, `capture` to true or false,
  `storage` to `off`, `project` or `task`, and `read` to `off`, `project` or `full-access`.
  An enabled managed capture uses an explicit read-only verification target. The declared
  target supplies the exact origin. Changing the capture setting invalidates bindings for that
  target. Storage and reading use the current policy. Enabling capture does not approve a site credential or transfer an existing approval
  to another target. An active site grant is still required. Hosts using the changed capture
  rules advertise `project-screenshot-policy-v1`. Without the setting
  a project captures and stores nothing, and only a person with full access reads a capture stored earlier.
  The active page must be on the opted-in origin throughout capture. Earlier HTTPS activity does
  not affect that opt-in.
  Stored screenshots from the opted-in origin are marked as possibly containing personal data
  and are confined to the source project. Configured storage checks the execution's frozen
  capture binding against the target and origin. For retained originals, including older
  records without target metadata, read policy follows the artifact's stored source project.
  Originals of project `fleet` need full access whatever the setting says: `site-agents` sees every project.
  Loopback preview and matrix capture retain their existing rules.
- Fleet production capture uses a task-linked, branchless, read-only `session_start` on project
  `fleet` with explicit `siteTargetId: "web"`, a mapped role eligible for project-browser, and a
  director authorized for the full scope of the `site-agents` principal. The task and session must
  still belong to Fleet. Only the managed run receives the capture binding. It uses the built-in
  `web` grant where Fleet has no site declaration, or the matching current declared grant with
  the same identity. The approved declared target reuses Fleet's existing private site-agents token.
  Before saving a production PNG the adapter rechecks the provider identity with that token and
  revalidates the grant generation. The private POST to Fleet's read-only `/api/ops/me` sends the
  exact granted origin as its `Origin` header and refuses redirects. The adapter allows only read requests
  on production during verification. The host must advertise `fleet-production-capture-v1`.
  The declared verification target uses that credential only in an eligible managed verification
  session. It is excluded from automatic selection, task defaults and standalone site passes.
- The outside Agent Access Hub exposes a restricted `session_start` to callers with full Fleet access
  and an existing grant for project `fleet`. Pass `projectId: "fleet"`, `siteTargetId: "web"`,
  `access: "read"`, `branch: false`, the verification task UUID, a mapped browser role such as `worker`,
  a stable request ID and the verification brief. The browser runs inside the new Fleet session.
  Check `site-agents` before the scenario and close the browser after it. Save the original PNG using
  `artifact_save` in that run. From the same granted outside connection, call
  `artifact_get {projectId: "fleet", artifactId}` for the original bytes and compare their SHA-256 with the
  stored hash. For a download URL returned for a larger PNG, send the same Hub connection's OAuth
  bearer with the GET. Fleet checks the downloading connection and its current authorization. The same
  `artifact_get` reply carries the saved [capture receipt](task-lifecycle.md#receipt-readback).
  Ordinary result reads likewise require full Fleet access for these PNGs. Record the viewport,
  installed release, capture time and restricted artifact IDs on
  the task. Keep image bytes out of PRs and logs.
- Task-linked managed production screenshots can return `observationRecorded` and the retained `observation` receipt.
  The receipt includes the capture ID, content SHA-256, observation times, available installation facts and gap reasons.
  The ID identifies the capture and its [observation records](task-lifecycle.md#observation-records).
  A recorded capture can have an unknown installation or executor. Save the original through `artifact_save` as
  usual. A receipt can only be resolved against that run's stored original. The adapter records the Chromium
  product and platform from its private browser connection. The executor provides its own version and platform.
- An authorized project agent can start a task-linked verification session with `session_start`.
  Pass the task ID as `taskId`, the declared target ID as `siteTargetId`, a mapped `role` eligible for that
  target, `access: "read"`, `branch: false`, and a first-turn brief in `text`. Read-only sessions can select
  targets with `verify_read_only` scope. Standard Fleet Review and detached reviewers do not support
  `siteTargetId`, even with `access: "read"` and `branch: false`: `session_start` refuses the request with 400
  before creating a session, naming `siteTargetId` and directing the caller to omit it for review or use a
  browser-eligible non-reviewer role such as `worker`. (Separately, outside Agent Access Hub `session_start`
  admits only task-linked read-only Fleet `web` verification for a non-reviewer role and refuses
  `role: "reviewer"` with 403 before session creation.) Workers and other browser-eligible non-reviewer roles
  remain the supported path for explicit `siteTargetId` selection.
  The selection belongs to the new session and is revalidated on each run. Omit `siteTargetId` to use the
  existing default or sole eligible target. Selection requires the usual project, role, host, and site grant checks.
- A declared target can set `explicitSessionOnly: true`. The default and task inheritance skip it.
  An active run keeps access only if its session named the target and the run did not inherit it from
  the task. Clearing the restriction or removing the target requires an authorized person.
  Agent edits must retain the restricted target ID and its flag. The setting controls selection
  independently of the site's credential and capture policy. In project `fleet`, such targets and a `screenshots`
  setting for `web` leave the built-in `web` site and the runs that name no target unchanged; see the
  [restricted Fleet verification target](../designs/fleet-project-access.md#restricted-fleet-verification-target).
- Task site target. A task stores one optional `siteTargetId` (`task_create`, `task_update`; an empty string clears
  it on update), kept in `completionRequirements.siteTargetId` and shown in the task view. A value given in the field
  or nested in `completionRequirements` is checked against the project's declared targets and the `worker` role, in
  the project the task resolves to (for a bot task, the bot's project), and refused with 409 and the causes of an
  explicit session target. Targets reserved for explicit sessions are refused.
- Run binding. A run's target is resolved once, when the run is queued (first start, recovery, continuation, a
  restored session), and frozen on the run: the task's target when it lists the run's role (never a reviewer), else
  the target the session's own start request named, else the project default or sole eligible target as selected by
  the run's frozen project revision. Session records are never rewritten; a task update binds only later runs. A
  change to defaults does not move a frozen binding. The current explicit-session restriction and
  the current site grant still apply. Capture requires the session's explicit selection, independent
  of any task default.
- For non-reviewer starts, `session_start` for a task that names a target and with a `siteTargetId` naming another
  one is refused with 409. The check runs after the idempotent replay lookup, so replaying the original request
  returns the existing session. Detached reviewers never reach this check because they never inherit a task's
  `siteTargetId` and are already refused 400 when `siteTargetId` is passed.
- A real grant change (the target changed or removed, its role binding or grant no longer valid) ends the run's
  binding; the browser refuses with `authority-changed`. A run with a site target that ends without a result while
  its binding is not granted fails as `blocked: site access unavailable (<reason>)` with the binding's refusal code,
  not as nothing delivered. The next run resolves its binding afresh.
- A refused explicit `siteTargetId` answers 409 with the first failing cause and its explanation, checked in
  this order: `target_not_declared` (no declared target has that ID, including a project with zero targets),
  `role_not_bound_to_target` (the target does not list the session role, or the role is not mapped to the
  session profile), `scope_not_eligible` (read-only access without
  `verify_read_only` scope). Checkout and caller-access checks (400/403,
  [start a conversation](../designs/fleet-conversations.md#start-a-conversation)) keep their place ahead of the
  target check; only the generic profile error comes after it. A refusal with an omitted `siteTargetId` keeps
  its existing codes.
- Placement by profile (T-FLT-1124): a session that names any `siteTargetId` is placed only on a host and profile that
  can give it the browser. A profile outside `execution.profiles` (or a project without `browser` in
  `execution.tools`) never receives the tool, so that placement is skipped with
  `coding tool unavailable: browser on <host> (profile <id> is not granted the browser)`. When no placement fits,
  the task stalls naming the missing capability before any run starts.
- A run of such a session that ends with nothing delivered and was started without the browser ends as
  `blocked: missing capability browser` with a Problem. It is not `Nothing delivered`, and automatic recovery spends
  no turn on it. To run it on a profile such as `coding-worker-codex`, add that profile to the project's
  `execution.profiles` (a project setting; the harness must support MCP servers).
  Such a stall goes straight to the owner stage: no bot recovery turn is admitted for it. The host must advertise both
  the `browser` tool and `agent-site-access-v1`.
- Task runs (T-FLT-1130) require the browser when `completionRequirements.requiredCapabilities` includes
  `browser`, a string `liveCheck` names a declared site target, or a sentence of `expectedOutcome`
  (including a Landing line) asks for a browser check on a declared target. A target is named by its origin's host
  or an ID with a non-letter character such as `dev-next`. Plain-word IDs such as `next` count only by origin.
  Legacy briefs match browser words or verify, check or confirm before the target in the same sentence. Action
  words inside a URL or target name do not count. Explicit browser exclusions, unrelated sentences, and ordinary
  health or deploy-job checks keep ordinary placement.
  No session `siteTargetId` is required. The host must advertise both `browser` and `agent-site-access-v1` and the
  project must grant the profile the browser. The advisory exemption does not apply. With no fit, the task waits
  with `coding tool unavailable: browser on <host>`, which takes precedence over other missing tools.
  Detached, read-only code reviewers do not inherit a task's browser requirement: they keep ordinary review
  placement without browser grants, while an explicit `siteTargetId` remains refused on standard and detached
  reviewers at `session_start` and still enforces browser placement and profile grants wherever present.
  A project whose `execution.tools` include `browser`, without declared site access, also needs a grant on the host
  that runs it, unless the coordinator hands its binding to that host: it does so only for a host in the project's
  environments that an owner holds, and placement asks the same rule. Each other host in the environments reports its
  grant as the readiness check `browser-grant`. A host without it is skipped before any start with
  `coding tool unavailable: browser on <host> (no browser grant for project <id> on this host; ...)`, after its tools
  are checked. The refusal is not tried again: the run waits and starts by itself once the host reports the grant. A
  start refused with `browser-project-not-granted` has the same effect for ten minutes on any host, unless the host
  reports a grant that began later. The missing grant belongs to the project: it opens no placement defect of the host,
  and it does not lower the health of the route.
  At delivery a required start checks both capabilities again. If one is missing, the original command waits.
  The same host can receive it once both capabilities return. Receipts for previously delivered commands still
  apply. Optional browser tools follow the legacy filtering rule.
  The task Problem (`problem:task-capability:<taskId>:browser`, data `taskId` and `missingCapability: browser`)
  closes on placement, including after a requirement correction, when there is no other pending browser
  placement wait for that task. An empty run that started without its required browser ends as
  `blocked: missing capability browser` and spends no automatic recovery turn.
