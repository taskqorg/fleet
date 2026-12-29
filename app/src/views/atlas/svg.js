// SVG primitives for the Atlas map. All string data enters through escaped labels or typed coordinates.
export const tone = (key) =>
  "var(--" +
  ({
    run: "id-sky",
    call: "id-teal",
    lab: "id-rose",
    task: "id-violet",
    question: "attention-fg",
    conversation: "id-sand",
    delivery: "id-lime",
    failed: "danger-fg",
    waiting: "attention-fg",
  }[key] ?? "fg-muted") +
  ")";
export const esc = (value) =>
  String(value ?? "")
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;");
export const tau = Math.PI * 2,
  sky = tone("run"),
  muted = "var(--fg-muted)",
  ink = "var(--fg)",
  red = tone("failed"),
  bg = "var(--bg)";
export const circle = (x, y, r, c, o = 1) =>
  '<circle cx="' +
  x +
  '" cy="' +
  y +
  '" r="' +
  r +
  '" fill="' +
  c +
  '" opacity="' +
  o +
  '"/>';
export const ring = (x, y, r, c, o = 0.5, d = "") =>
  '<circle class="rim" cx="' +
  x +
  '" cy="' +
  y +
  '" r="' +
  r +
  '" fill="none" stroke="' +
  c +
  '" opacity="' +
  o +
  '" ' +
  d +
  "/>";
export const text = (x, y, s, c = ink, z = 12, b = 530, al = "middle") =>
  '<text x="' +
  x +
  '" y="' +
  y +
  '" dominant-baseline="central" text-anchor="' +
  al +
  '" font-size="' +
  z +
  '" font-weight="' +
  b +
  '" fill="' +
  c +
  '">' +
  esc(s) +
  "</text>";
export const group = (cmd, label, html) =>
  '<g role="button" tabindex="0" data-do="' +
  esc(cmd) +
  '" aria-label="' +
  esc(label) +
  '"><title>' +
  esc(label) +
  "</title>" +
  html +
  "</g>";
export const diamond = (x, y, r) =>
  '<path d="M' +
  x +
  " " +
  (y - r) +
  "l" +
  r +
  " " +
  r +
  " -" +
  r +
  " " +
  r +
  " -" +
  r +
  " -" +
  r +
  'Z" fill="' +
  red +
  '" stroke="' +
  bg +
  '" stroke-width="1"/>';
export const svg = (w, h, s) =>
  '<svg aria-label="Atlas map" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ' +
  w +
  " " +
  h +
  '">' +
  s +
  "</svg>";
export const num = (x) => +x.toFixed(2);
export const curve = (p, q, x, y, c, o, z = 1) =>
  '<path d="M' +
  p +
  " C" +
  x +
  " " +
  y +
  " " +
  q +
  '" stroke="' +
  c +
  '" opacity="' +
  o +
  '" stroke-width="' +
  z +
  '" fill="none"/>';
export const limit = (x, a, b) => Math.max(a, Math.min(b, x));
export const van = (i) => {
  let n = 0,
    f = 0.5;
  for (i++; i; i >>= 1, f /= 2) n += f * (i & 1);
  return n;
};
export function hash(k) {
  let v = 2166136261;
  for (let c of k) v = Math.imul(v ^ c.charCodeAt(0), 16777619);
  return (v >>> 0) / 4294967296;
}
export const mix = (a, b, p) =>
  "color-mix(in srgb," + a + " " + Math.round(p * 100) + "%," + b + ")";
export const polar = (x, y, r, a) => [
  num(x + r * Math.cos(a)),
  num(y + r * Math.sin(a)),
];
export const poly = (arr, c, width, alpha) =>
  '<path d="M' +
  arr.join(" L") +
  '" stroke="' +
  c +
  '" stroke-width="' +
  width +
  '" fill="none" stroke-opacity="' +
  alpha +
  '" stroke-linecap="round" stroke-linejoin="round"/>';
