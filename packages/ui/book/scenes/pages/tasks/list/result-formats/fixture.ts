import type { ArtifactMeta } from '../../../../../../src/index.ts';
import { pdfBytes } from './compare-fixtures.ts';
import { MEDIA } from './media.ts';

export const project = 'Harbour Observatory';
export const resultOwner = { code: 'T-DEMO-12', title: 'Check the morning waterline' };
export const imageDescription = 'Synthetic harbour survey chart with a rising waterline and four sampling points';
const svg = '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 480 240" role="img" aria-label="Three harbour sampling stations"><rect width="480" height="240" fill="#132638"/><path d="M40 188H440M40 120H440M40 52H440" fill="none" stroke="#365470"/><path d="M85 163L240 81L395 132" fill="none" stroke="#81e0cb" stroke-width="4"/><g fill="#81e0cb"><circle cx="85" cy="163" r="9"/><circle cx="240" cy="81" r="9"/><circle cx="395" cy="132" r="9"/></g><g fill="#edf5fc" font-size="16" font-family="system-ui"><text x="62" y="202">West</text><text x="211" y="63">Central</text><text x="379" y="166">East</text></g></svg>';
const html = `<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src 'unsafe-inline'; form-action 'none'; base-uri 'none'">
<title>Station brief</title>
<style>body{margin:0;padding:24px;font:16px system-ui;color:#17283e;background:#edf5fc}h1{font-size:22px;margin:0 0 12px}p{line-height:1.5}summary{cursor:pointer;min-height:44px;align-content:center}details{border-top:1px solid #8ba3b9;margin-top:20px}</style>
<h1>Harbour station brief</h1><p>Three stations reported within the sampling window.</p>
<details><summary>Show sample notes</summary><p>Central station uses the north pier gauge.</p></details>
</html>`;
const md = '# Harbour survey\n\nThree stations reported in the morning window.\n\n- West pier recorded 1.20 m.\n- Central pier recorded **1.45 m**.\n\n> East pier will be surveyed again tomorrow.\n';
const diff = `diff --git a/stations.csv b/stations.csv
--- a/stations.csv
+++ b/stations.csv
@@ -1,3 +1,3 @@ Morning survey
 station,metres
 West,1.20
-Central,1.40
+Central,1.45
diff --git a/notes.md b/notes.md
--- a/notes.md
+++ b/notes.md
@@ -1,2 +1,2 @@ East pier
 # East pier
-Visit today.
+Visit tomorrow.
`;

const encode = (s: string) => new TextEncoder().encode(s);
const dataUrl = (media: string, s: string) => 'data:' + media + ';charset=utf-8,' + encodeURIComponent(s);
export type Entry = ArtifactMeta & { label: string; code: string; src: string; bytes: Uint8Array };

function sample(
  key: string, index: number, name: string, mediaType: string, label: string,
  payload: string, base64 = false,
): Entry {
  const bytes = base64 ? Uint8Array.from(atob(payload), c => c.charCodeAt(0)) : encode(payload);
  const src = base64 ? 'data:' + mediaType + ';base64,' + payload : dataUrl(mediaType, payload);
  // ArtifactView appends /preview for HTML. The fragment keeps that suffix out of the inline fixture bytes.
  return { id: key, name, mediaType, label, code: 'R-DEMO-' + index, size: bytes.length, bytes,
    src: mediaType === 'text/html' ? src + '#preview' : src };
}

// One inert fixture per accepted source-only MIME type. Only the YAML tests long-line reflow.
const longStationKey = 'harbour-' + 'east-pier-'.repeat(32) + 'end';
export const sourceSamples = {
  yaml: sample('yaml', 23, 'source-sample.yaml', 'application/yaml', 'YAML',
    '# Synthetic station configuration\nstation: West pier\nstation_key: ' + longStationKey + '\n'),
  toml: sample('toml', 24, 'source-sample.toml', 'application/toml', 'TOML',
    '# Synthetic station configuration\n[station]\nname = "West pier"\n'),
  xml: sample('xml', 25, 'source-sample.xml', 'application/xml', 'XML',
    '<station code="WEST">\n  <name>West pier</name>\n</station>\n'),
  sql: sample('sql', 26, 'source-sample.sql', 'application/sql', 'SQL',
    "-- Synthetic source\nSELECT 'West pier' AS station;\n"),
  shell: sample('shell', 27, 'source-sample.sh', 'application/x-sh', 'Shell source',
    "# Synthetic source\nstation='West pier'\n"),
};

/** Supply the shared reader with the fixture bytes. */
export function readSample(sample: Entry, init?: RequestInit) {
  const range = new Headers(init?.headers).get('range')?.match(/^bytes=(\d+)-(\d+)$/);
  const bytes = range ? sample.bytes.slice(Number(range[1]), Number(range[2]) + 1) : sample.bytes.slice();
  return Promise.resolve(new Response(bytes, {
    status: range ? 206 : 200,
    headers: {
      'Content-Type': sample.mediaType,
      'Content-Length': String(bytes.length),
      ...(range ? { 'Content-Range': 'bytes ' + range[1] + '-' + range[2] + '/' + sample.size } : {}),
    },
  }));
}

const incrementalSize = 137315;
const incrementalPrefix = JSON.stringify({
  rows: Array.from({ length: 512 }, (_, index) => ({ station: index + 1, label: 'Synthetic survey reading' })),
}).slice(0, -1) + ',"note":"';
const incrementalJson = incrementalPrefix + 'a'.repeat(incrementalSize - incrementalPrefix.length - 2) + '"}';

// Complete first line and part of the second in the first 64 KiB. The last line has no trailing newline.
const completedReading = JSON.stringify({
  station: 'West pier',
  observations: Array.from({ length: 84 }, (_, n) => 'Gauge ' + (n + 1) + ' verified during the morning survey. Reading retained for the station review.'),
}) + '\n';
const partialReading = '{"station":"Central pier",';
const readingStart = '"reading":"final ';
const pagedNdjson = completedReading + partialReading
  + ' '.repeat(65536 - completedReading.length - partialReading.length - readingStart.length)
  + readingStart + 'reading"}';

export const samples = {
  ...sourceSamples,
  png: sample('png', 1, 'harbour-waterline.png', 'image/png', 'PNG', MEDIA.png, true),
  jpeg: sample('jpeg', 2, 'harbour-waterline.jpg', 'image/jpeg', 'Other raster · JPEG', MEDIA.jpeg, true),
  svg: sample('svg', 3, 'stations.svg', 'image/svg+xml', 'SVG', svg),
  html: sample('html', 4, 'station-brief.html', 'text/html', 'HTML', html),
  markdown: sample('markdown', 5, 'survey.md', 'text/markdown', 'Markdown', md),
  'plain-markdown': sample('plain-markdown', 6, 'field-notes.md', 'text/plain', 'Markdown served as plain text', md),
  json: sample('json', 7, 'station-summary.json', 'application/json', 'JSON', JSON.stringify({
    survey: 'Morning window', stations: 3, manualCheck: null,
    waterline: { unit: 'm', west: 1.2, central: 1.45 }, followUp: ['East pier'],
  }, null, 2)),
  jsonl: sample('jsonl', 8, 'readings.jsonl', 'application/x-ndjson', 'JSON Lines',
    [{ station: 'West', metres: 1.2, check: null }, { station: 'Central', metres: 1.45, check: 'verified' }].map(x => JSON.stringify(x)).join('\n') + '\n'),
  diff: sample('diff', 9, 'morning-adjustment.diff', 'text/x-diff', 'Diff', diff),
  csv: sample('csv', 10, 'stations.csv', 'text/csv', 'CSV', 'Station,Metres,Reading\nWest,1.20,Verified\nCentral,1.45,"Checked, repeated"\nEast,,Revisit\n'),
  log: sample('log', 11, 'survey.log', 'text/plain', 'Plain text / log', '08:00  Survey started\n08:05  West pier sampled\n08:20  Central pier sampled\n08:38  Report generated\n'),
  video: sample('video', 12, 'waterline.webm', 'video/webm', 'Video', MEDIA.video, true),
  pdf: sample('pdf', 19, 'synthetic-design-release.pdf', 'application/pdf', 'PDF · download only', pdfBytes, true),
  archive: sample('archive', 13, 'survey-bundle.zip', 'application/zip', 'Archive', MEDIA.archive, true),
  unsupported: sample('unsupported', 14, 'instrument.dat', 'application/octet-stream', 'Other unsupported', 'Synthetic instrument data\n'),
  'malformed-json': sample('malformed-json', 20, 'damaged-reading.json', 'application/json', 'Malformed JSON',
    '{\n  "station": "West pier",\n  "metres": 1.2,\n  "verified": tru\n}\n'),
  'split-ndjson': sample('split-ndjson', 21, 'streamed-readings.ndjson', 'application/x-ndjson', 'NDJSON across two reads', pagedNdjson),
  'image-error': sample('image-error', 22, 'damaged-waterline.png', 'image/png', 'PNG decode error', 'iVBORw0KGgo=', true),
  'regression-ndjson': sample('regression-ndjson', 16, 'four-readings.ndjson', 'application/x-ndjson', 'Four-record NDJSON fixture',
    ['West', 'Central', 'East', 'North'].map((station, index) => JSON.stringify({ station, sample: index + 1 })).join('\n') + '\n'),
  'regression-json': sample('regression-json', 17, 'incremental-readings.json', 'application/json', 'Incremental JSON fixture', incrementalJson),
  'regression-txt': sample('regression-txt', 18, 'field-notes.txt', 'text/plain', 'TXT fixture', 'Synthetic notes for the harbour survey.\n'),
  large: { id: 'large', name: 'yearly-survey.json', mediaType: 'application/json', label: 'Large JSON', code: 'R-DEMO-15',
    size: 524288000, src: '', bytes: new Uint8Array() },
} satisfies Record<string, Entry>;
export type Format = keyof typeof samples;
export type EntrySurface = 'task' | 'message' | 'question';

export const contexts = {
  task: { label: 'Task', title: 'Check the morning waterline', owner: 'Survey lead', source: 'Task · Results',
    code: 'T-DEMO-12', kind: 'task', detail: 'Results', opening: 'The morning survey is complete. Review the waterline against the station notes.' },
  message: { label: 'Message', title: 'Morning survey conversation', owner: 'Survey worker', source: 'Message · Morning survey conversation',
    code: 'C-DEMO-8', kind: 'conversation', detail: 'Message', opening: 'The west and central measurements agree with the morning report. Here is the waterline chart.' },
  question: { label: 'Question', title: 'Use the morning reading?', owner: 'Harbour reviewer', source: 'Question · Details',
    code: 'Q-DEMO-3', kind: 'question', detail: 'Details', opening: 'Use this waterline for the station report, or request another reading.' },
} as const;

export const families = [
  ['png', false], ['jpeg', false], ['svg', true], ['html', true], ['markdown', true], ['plain-markdown', true],
  ['json', true], ['jsonl', true], ['regression-ndjson', true], ['regression-json', true], ['regression-txt', false], ['diff', true], ['csv', true], ['log', false], ['video', false],
  ['pdf', false], ['archive', false], ['unsupported', false],
  ['yaml', false], ['toml', false], ['xml', false], ['sql', false], ['shell', false],
] as const;

export const states = {
  placed: 'Placed copy', loading: 'Loading', absent: 'No online copy', error: 'Error and retry',
  'malformed-json': 'Malformed JSON · stored text', 'split-ndjson': 'NDJSON · record split across reads',
  'image-error': 'PNG · decode error', disabled: 'Preview disabled', 'not-entitled': 'No result access', large: 'Large document metadata',
};
