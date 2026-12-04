# Managed browser access

Project browser grants, readiness, secret handling, private scenes, and DAM production verification. These rules extend the [Fleet contract](../../fleet.md).

## Browser runtime

- Project-browser production access uses an exact HTTPS origin and scoped secret headers. The coordinator manages
  Fleet's site-agents credentials. Other projects use host-local or coordinator bindings under the project and host
  grant. Credentials travel only by private IPC and authenticated host channel. Preview grants are separate.
  Hosts probe readiness before launch, including Fleet navigation and identity. Generic file probes stay on-origin
  and refuse redirects. Launch waits for Chromium's complete endpoint. Readiness findings distinguish startup
  failures. Browser errors give redacted reasons and next actions. Refusals preserve healthy pages. Never replay
  uncertain operations. Fence loss closes the browser. See [coding execution](../configuration.md#coding-execution).
- Managed production generation checks accept only the configured Node executable under the registered
  execution and generation guardian, with matching process identities and owner UID. Authority retrieval
  and other generation operations require the executor executable. A stale production grant fails closed.
- On ordinary granted pages, `navigate`, `evaluate`, `click`, `fill`, `press` and `drag`
  return the redacted `result`, `url` and `title`. Actions without a return value use `null`
  for `result`. The browser collects and returns rendered body `text` for these actions only
  when `includeText` is explicitly `true`. The dedicated `read` operation still returns rendered
  page text. DAM production calls follow the fixed-result contract below.
- Fleet's official designer can open a private scene built in its checkout through the managed browser without
  listening on a port. The executor verifies the run-scoped recipe and HTML. It opens a fresh credential-free
  Chromium process with OS network denial and serves only that document through browser interception.
  See [scene capture](../../packages/ui/book/README.md#capture).
- Fleet Lab can opt into `capture_matrix` on granted loopback previews. Each ordered frame specifies its URL,
  desktop or mobile viewport, color scheme, page assertion, and viewport or selector PNG capture. The adapter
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

## Site access grants

- R-PROJECT-SITE-ACCESS. Project settings declare agent site-access intent by exact HTTPS origin, role and scope.
  An independent owner grant binds the intended principal and probe to private credentials. Live access requires that
  grant, the run's director and role, task access, and a verified host. Preview access is independent.
  Setup reads current evidence without starting jobs. An explicit non-web project has no site-access attention.
  Setup findings are advisory. Tasks that require live verification still prove the requested scenario.
  See [Agent Site Access](../designs/fleet-project-access.md#agent-site-access).
