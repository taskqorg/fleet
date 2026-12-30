export default `
.resource-queue { container: resource-queue / inline-size; min-inline-size: 0; margin-block: var(--space-3); }
.resource-queue .dsec { margin-block: 0; }
.rq-summary, .rq-capacity, .rq-holder {
  display: flex; flex-wrap: wrap; align-items: baseline; justify-content: space-between;
  gap: var(--space-2) var(--space-3);
  padding: var(--space-2) var(--space-3);
}
.rq-summary, .rq-holder, .rq-note { color: var(--fg-muted); font-size: var(--font-size-sm); }
.rq-capacity, .rq-request { border-block-start: 1px solid var(--line); }
.resource-queue .rq-request > summary {
  display: grid; grid-template-columns: auto minmax(0, 1fr) auto; align-items: start;
  gap: var(--space-2); padding: var(--space-2) var(--space-3); min-block-size: var(--size-hit-phone, 44px);
}
.resource-queue .rq-request[open] > summary .live-chevron { rotate: 90deg; }
.rq-request-text { display: grid; min-inline-size: 0; gap: var(--space-1); overflow-wrap: anywhere; }
.rq-cause { color: var(--fg-muted); }
.rq-detail { padding: var(--space-1) var(--space-3) var(--space-3); overflow-wrap: anywhere; }
.rq-detail dl { display: grid; grid-template-columns: minmax(0, 7.5rem) minmax(0, 1fr); gap: var(--space-2); }
.rq-detail dt { color: var(--fg-muted); }
.rq-detail dd { margin: 0; }
.rq-detail p, .rq-note { margin: 0; }
.rq-note { padding: var(--space-2) var(--space-3); }
@container resource-queue (max-width: 16rem) {
  .rq-detail dl { grid-template-columns: minmax(0, 1fr); }
  .rq-detail dd + dt { margin-block-start: var(--space-2); }
  .resource-queue .ec-reference { max-inline-size: 100%; }
  .resource-queue .ec-code { min-inline-size: 0; white-space: normal; overflow-wrap: anywhere; }
  .resource-queue .ec-copy { flex: none; }
}
`;
