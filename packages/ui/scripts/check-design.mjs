// Design report (D6): hard source checks plus warnings for reviewers and the owner.
// pnpm run check:design builds the book first (it is not committed); run pnpm run book before calling this file directly.
// Usage: pnpm run check:design [files or folders...]   (default: packages/ui)
import { readFileSync, readdirSync, statSync, existsSync } from 'node:fs';
import { join, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { designSourceProblems } from './design-sources.mjs';
import { execFileSync } from 'node:child_process';
import { mkdirSync, appendFileSync, writeFileSync } from 'node:fs';
import { build } from 'esbuild';
import { contrastProblems } from './tokens.mjs';
import { operatorAppPostgresEnv } from './operator-app-postgres.mjs';
import { solidEsbuildPlugin } from './solid-esbuild.mjs';

const root = fileURLToPath(new URL('../../../', import.meta.url));
// Everything printed also goes to design-report/report.txt (CI uploads it).
const reportDir = resolve(root, process.env.FLEET_DESIGN_REPORT_DIR ?? 'design-report');
mkdirSync(reportDir, { recursive: true });
const reportFile = join(reportDir, 'report.txt');
writeFileSync(reportFile, '');
const log = console.log;
console.log = (...a) => { log(...a); appendFileSync(reportFile, a.join(' ') + '\n'); };
const targets = process.argv.slice(2).length ? process.argv.slice(2) : ['packages/ui', 'app'];
const files = [];
const walk = p => { const s = statSync(p); if (s.isDirectory()) { if (!/node_modules|dist/.test(p)) readdirSync(p).forEach(f => walk(join(p, f))); } else if (/\.(tsx?|css|html)$/.test(p)) files.push(p); };
targets.forEach(t => walk(join(root, t)));

// Each rule: id, what it looks for, where it applies, the advice.
const RULES = [
  { id: 'tokens', re: /#[0-9a-fA-F]{3,8}\b/g, where: f => !/tokens\.json$/.test(f) && /\.(tsx?|css)$/.test(f), say: 'raw colour; use a colour token (tokens.md)' },
  { id: 'tokens', re: /style=\{\{[^}]*\b\d+px/g, where: f => /\.tsx$/.test(f), say: 'raw px in inline style; use a size token' },
  { id: 'OR-8', re: /<svg\b/g, where: f => /\.tsx?$/.test(f), say: 'inline SVG; use <Icon name> from the registry' },
  // OR-8: emoji (pictographs, minus the text marks © ® ™ and the arrows OR-7 owns) and icon fonts.
  { id: 'OR-8', re: /(?![\u00a9\u00ae\u2122\u2190-\u21ff\u2b05-\u2b07])\p{Extended_Pictographic}\ufe0f?/gu, where: f => /\.(tsx?|html)$/.test(f), say: 'emoji; use <Icon name> from the registry, or the word' },
  { id: 'OR-8', re: /\b(?:material-(?:icons|symbols)[\w-]*|fa[srlbd]? fa-[\w-]+|bi bi-[\w-]+|codicon-[\w-]+|glyphicon-[\w-]+)\b|font-family:[^;}]*(?:Material (?:Icons|Symbols)|Font ?Awesome|bootstrap-icons|codicon)/gi, where: f => /\.(tsx?|css|html)$/.test(f), say: 'icon font; use <Icon name> from the registry' },
  { id: 'OR-2', re: /\b(toLocaleDateString|toLocaleTimeString|Intl\.DateTimeFormat|Intl\.RelativeTimeFormat)\b|new Date\([^)]*\)\.(getHours|getDate|getMonth)/g, where: f => /\.tsx?$/.test(f) && !/src\/format\.ts$/.test(f), say: 'date formatting outside packages/ui/src/format.ts' },
  { id: 'OR-25', re: /100d?vh/g, where: () => true, skip: line => /^\.shell\{/.test(line), say: 'viewport height outside the shell; only .shell takes it (patterns/app-shell.md)' },
  { id: 'OR-7', re: /[↑↓▲▼⬆⬇]/g, where: f => /\.(tsx|html)$/.test(f), say: 'direction arrow; show change with the value tint' },
  // OR-7: an arrow icon beside a value or in a pill. Icons on or inside buttons (jump, previous/next) and the sort icons are actions, not direction.
  { id: 'OR-7', re: /<(?!Button\b|MenuTrigger\b)[A-Z]\w*\b[^>]*?\b(?:name|icon)=\{?["'`](?:arrow-(?:up|down)|trending-(?:up|down)|move-(?:up|down)|triangle(?:-down)?)["'`]/g, where: f => /\.tsx$/.test(f), inAction: true, say: 'arrow icon beside a value or in a pill; show change with the value tint and say it in words (`12 new`)' },
  { id: 'OR-9', re: /<select\b/g, where: f => /\.tsx$/.test(f), say: 'select; long collections use VirtualList or a searchable scope control' },
  { id: 'OR-38', re: /\b\w*[iI]d\)?\.slice\(0, ?\d+\)|>T-\{/g, where: f => /\.tsx$/.test(f), say: 'short UUID or hand-made code shown; render <EntityCode> (D17)' },
  // OR-36: a button or menu labelled Filter or "… filters" (Clear filters and Remove filter chips are allowed).
  // OR-44: an entity named by hand (a code in an `id` or `mono` span) instead of EntityCode; a row that is itself a link to the entity (pw-line, live rows) keeps its code as text (help, not block).
  { id: 'OR-44', re: /<(?:span|a|code|b|strong)\b[^>]*class=(?:"[^"]*\b(?:id|mono)\b[^"]*"|\{[^}]*['"](?:id|mono)['"][^}]*\})[^>]*>\s*\{[^}]*\b(?:\w+\.)?(?:code|taskCode|sessionCode|prNumber|number)\b[^}]*\}/g, where: f => /\.tsx$/.test(f) && !/controls\/overlays\.tsx$/.test(f) && !/\/book\//.test(f), skip: line => /pw-line-m|lr-main/.test(line), say: 'an entity reference made by hand; render <EntityCode kind form> for its live state and card (controls/entity-card.md)' },
  { id: 'OR-36', re: /<(?:Button|MenuTrigger|button)\b[^>]*?\b(?:aria-)?label=\{?["'`](?!Clear\b|Remove\b)(?:[^"'`]*\s)?filters?["'`]|<MenuTrigger\b[^>]*>\s*Filters?\s*</gi, where: f => /\.tsx$/.test(f), say: 'Filter button; filters are typed in search with the query syntax (OR-32)' },
  { id: 'OR-35', re: /seg-label">Group</g, where: f => /\.tsx$/.test(f), say: '"Group" as a word; use GroupControl (registry icon with tooltip)' },
  { id: 'OR-15', re: /Back to /g, where: f => /\.(tsx|html)$/.test(f), say: 'text back link; use an icon, or rely on browser Back' },
  { id: 'OR-45', re: /badge t-attention.*override/g, where: f => /\.tsx$/.test(f), say: 'override attention badge; show only differing values without override badge or t-attention tone' },
  { id: 'OR-46', re: /<nav[^>]*class="[^"]*\bsub-nav\b/g, where: f => /\.(tsx|html)$/.test(f), say: 'horizontal <nav class="sub-nav"> above columns; use Control Column tree/list and one ShellHeader' },
  // OR-48: Control Column catalogues use ListPagePanel or CatalogueTree; hosts.tsx and runners.tsx use vl-wrap only in Work Area panels.
  { id: 'OR-48', re: /class="vl-wrap"/g, where: f => /app\/src\/views\/[^/]+\.tsx$/.test(f) && !/app\/src\/views\/(hosts|runners)\.tsx$/.test(f), say: 'raw vl-wrap catalogue in view; use ListPagePanel or CatalogueTree in Control Column' },
  { id: 'OR-48', re: /<header[^>]*class="page-h"[^>]*>[\s\S]{0,300}label="New /g, where: f => /app\/src\/views\/[^/]+\.tsx$/.test(f), say: 'section "New …" action inside <header class="page-h">; move it to <ShellActions>' },
  { id: 'OR-49', re: /role="tablist"/g, where: f => /\.tsx$/.test(f) && !/controls\/tables\.tsx$/.test(f), say: 'raw role="tablist"; use TabBar from packages/ui' },
  { id: 'OR-65', re: /label=\{?[`'"](?:Show (?:more|less)|Load more|Older|Newer)\b|label=\{`\+\$\{[^`]*\} more`\}/g, where: f => /\.tsx$/.test(f), skip: (line, file) => file === 'packages/ui/src/infinite.tsx' && line.includes('kind="quiet" label="Load more"'), say: 'toggle pagination; lists load on scroll (InfiniteList, ListEnd) and card previews open the full list from their title' },
];
// An icon that is the child of an open <Button>, <button> or <MenuTrigger> is an action, not a direction mark (OR-7).
const inAction = (text, at) => {
  const opens = [...text.slice(Math.max(0, at - 600), at).matchAll(/<(Button|button|MenuTrigger)\b[^>]*?(\/?)>|<\/(Button|button|MenuTrigger)>/g)];
  let depth = 0;
  for (const m of opens) if (m[3]) depth = Math.max(0, depth - 1); else if (!m[2]) depth++;
  return depth > 0;
};
const warn = [];
for (const f of files) {
  const text = readFileSync(f, 'utf8');
  for (const r of RULES) if (r.where(f)) for (const m of text.matchAll(r.re)) {
    const line = text.slice(0, m.index).split('\n').length;
    if (r.skip?.(text.split('\n')[line - 1], relative(root, f)) || (r.inAction && inAction(text, m.index))) continue;
    warn.push(`${relative(root, f)}:${line}  ${r.id}  ${r.say}  [${m[0].slice(0, 30)}]`);
  }
}
// OR-14: interactive elements inside floating layers (markup heuristic on tsx). Sticky or fixed panels are caught on the rendered page (tests/ui/layout.check.ts).
// OR-32: the Spotlight palette (data-ui="spotlight", packages/ui/src/controls/navigation.tsx) is the one allowed floating working tool; a second one warns.
// OR-44: the entity card (data-ui="entity-card", packages/ui/src/controls/overlays.tsx) is an informational dialog: facts, Open and copy actions only.
let palettes = 0, cards = 0;
for (const f of files.filter(f => /\.tsx$/.test(f))) {
  const t = readFileSync(f, 'utf8');
  for (const m of t.matchAll(/role="dialog"|popover=/g)) {
    const line = t.split('\n')[t.slice(0, m.index).split('\n').length - 1];
    if (/data-ui="spotlight"/.test(line) && /packages\/ui\/src\/controls(\/.*)?\.tsx$/.test(f) && ++palettes === 1) continue;
    if (/data-ui="entity-card"/.test(line) && /packages\/ui\/src\/controls(\/.*)?\.tsx$/.test(f) && ++cards === 1) continue;
    warn.push(`${relative(root, f)}  OR-14  floating layer found; it may hold only information (OR-32: Spotlight is the only exception)`);
  }
}
const failures = designSourceProblems(root);
// Icons must take the theme colour (currentColor), never a fixed fill or stroke (D12).
for (const [name, svg] of Object.entries(JSON.parse(readFileSync(join(root, 'packages/ui/icons.json'), 'utf8')))) {
  const tag = svg.match(/<svg[^>]*>/)?.[0] ?? '';
  if (!/\sfill=/.test(tag) || /(fill|stroke)="#/.test(svg)) warn.push(`packages/ui/icons.json  icon "${name}"  fixed or default colour; use fill/stroke currentColor`);
}
for (const p of contrastProblems()) warn.push(`packages/ui/tokens.json  UR-42  contrast ${p}; darken the foreground or change the pair`);

// Performance target: initial JavaScript of the UI package (D6: ≤ 200 KB, a target, not a stop).
const ui = await build({ entryPoints: [join(root, 'packages/ui/src/index.ts')], bundle: true, minify: true, write: false, format: 'esm', conditions: ['solid'], plugins: [solidEsbuildPlugin()], loader: { '.json': 'json' } });
const kb = ui.outputFiles[0].contents.length / 1024;

let tests = 'passed';
try { execFileSync(process.execPath, ['--test', 'tests/ui/format.test.ts'], { cwd: root, stdio: 'pipe' }); } catch { tests = 'FAILED (run node --test tests/ui/format.test.ts)'; }

const managedBrowser = process.env.FLEET_DESIGN_MANAGED_BROWSER === '1';
const localBrowser = (script, options = {}) => {
  if (managedBrowser) return 'not run here (use managed project-browser for render evidence)';
  return execFileSync(process.execPath, [script], { cwd: root, stdio: 'pipe', ...options }).toString().trimEnd();
};
let scroll;
try { scroll = localBrowser('tests/ui/scroll.check.mjs'); } catch (e) { scroll = `not run (${String(e.message).split('\n')[0]})`; }
let ux;
try { ux = localBrowser('tests/ui/ux.check.mjs'); } catch (e) { ux = `- UX checks not run (${String(e.message).split('\n')[0]})`; }
// A failed child's cause is its last stderr line (an exception message), not "Command failed: …"; the PR comment quotes it.
const cause = e => {
  if (e.signal === 'SIGTERM') return 'timed out after 300 s';
  // Node prints an uncaught error as a source frame, a caret line, then the message; log lines come before it.
  const lines = (e.stderr?.toString() ?? '').split('\n').map(l => l.trim());
  const caret = lines.findIndex(l => /^\^+$/.test(l));
  const message = lines.slice(caret + 1).find(l => l && !/^at |^node:internal|^\d{4}\/\d\d\/\d\d /.test(l));
  return (message ?? String(e.message).split('\n')[0]).slice(0, 300);
};
let appCheck;
try {
  appCheck = existsSync(join(root, 'dist/app/index.html'))
    ? localBrowser('tests/ui/app.check.ts', { timeout: 300000, env: operatorAppPostgresEnv(root, { managedBrowser }) })
    : '    not run (run npm run build first)';
} catch (e) {
  appCheck = `${e.stdout?.toString().trimEnd() ? e.stdout.toString().trimEnd() + '\n' : ''}    not run (${cause(e)})`;
}
let breaks;
try { breaks = localBrowser('tests/ui/layout-break.check.mjs'); } catch (e) { breaks = (e.stdout?.toString().trim() || `not run (${String(e.message).split('\n')[0]})`); }
let trace;
try { trace = localBrowser('tests/ui/trace.check.mjs').replace(/\n/g, '\n    '); } catch (e) { trace = `not run (${String(e.message).split('\n')[0]})`; }
// Legacy web platform patterns (modern-web-guidance legacy-scan, pinned in package.json; AGENTS.md, Web UI work). The scan
// covers the guides with deterministic rules only; each finding still needs its keepWhen/dropWhen check before a change.
let legacy;
try {
  const bin = join(root, 'node_modules/.bin/modern-web-guidance');
  const scans = ['app/src', 'packages/ui/src'].map(dir => ({ dir, r: JSON.parse(execFileSync(bin, ['legacy-scan', dir, '--json'], { cwd: root, stdio: 'pipe', timeout: 120000 }).toString()) }));
  const lines = scans.flatMap(({ dir, r }) => (r.guides ?? []).flatMap(g => (g.rules ?? []).map(x => `${dir}: ${x.ruleId} ×${x.count} (${(x.findings ?? []).slice(0, 2).map(f => `${f.file}:${f.line}`).join(', ')}${x.count > 2 ? ', …' : ''})`)));
  legacy = lines.length ? `${lines.length} rules with findings (check each against the guide's keepWhen/dropWhen):\n    ${lines.join('\n    ')}` : 'none';
} catch (e) { legacy = `not run (${String(e.message).split('\n')[0]})`; }
console.log(`Design report for ${targets.join(', ')}: ${files.length} files`);
console.log(`- packages/ui JavaScript: ${kb.toFixed(0)} KB minified (target ≤ 200 KB)${kb > 200 ? '  OVER TARGET' : ''}`);
console.log(`- formatter tests: ${tests}`);
console.log(`- scroll anchor on insert (book list): ${scroll}`);
console.log(`- page specs against mockups:\n    ${trace}`);
console.log(ux);
console.log(`- layout checks against injected breaches (OR-24 to OR-27, OR-41 to OR-43): ${breaks}`);
console.log(`- operator app (dist/app, coordinator on PGlite):\n${appCheck}`);
console.log(`- legacy web patterns (modern-web-guidance legacy-scan): ${legacy}`);
console.log(warn.length ? `- ${warn.length} source warnings:\n  ${warn.join('\n  ')}` : '- source checks: no warnings');
if (failures.length) { console.log(`- FAILED: ${failures.length} hard source findings:\n  ${failures.join('\n  ')}`); process.exitCode = 1; }
console.log('Rules: docs/design-system/owner-rules.md. Deterministic source checks are required. Other findings are advisory.');
