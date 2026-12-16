import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { existsSync } from 'node:fs';
import { join } from 'node:path';
import { appImports, UnparsedSource } from '../../packages/ui/scripts/design-app-imports.mjs';
import { DesignBlocked, sha, VerificationWait } from './provider.mjs';

const maxArchive = 96 * 1024 * 1024;
const sha256 = bytes => createHash('sha256').update(bytes).digest('hex');
export const sourcePath = path => typeof path === 'string' && path.length < 512 && path.split('/').every(
  part => /^[A-Za-z0-9_.@+ -]{1,120}$/.test(part) && !['.', '..', '.git'].includes(part.toLowerCase()));

export function fetchGitObjects(gitAt, slot, objects, remote, source, negotiationTip) {
  gitAt(slot, ['init', '--bare', '.']);
  gitAt(slot, ['fetch', '--keep', '--no-tags', '--no-write-fetch-head', '--no-recurse-submodules',
    '--no-auto-maintenance', '--no-write-commit-graph', '--refmap=',
    ...(negotiationTip ? ['--negotiation-tip=' + negotiationTip] : []), '--', remote, 'refs/heads/main', source],
  { GIT_ALTERNATE_OBJECT_DIRECTORIES: JSON.stringify(objects) });
}

// This Git process only reads objects. It has no checkout, hooks, helpers or credentials.
// Git attributes that change the bytes `git archive` exports (the render build and the release package both start from an
// archive): export-ignore and export-subst, text and end-of-line conversion, ident expansion, filter drivers and
// re-encoding. A line's first token is its pattern; `[attr]` macro definitions are read the same way. Merge, diff and
// other attributes never reach an exported file, which is why `.gitattributes` is nonvisual by rule (design-impact.mjs).
const exportAttribute = /(?:^|\s)[-!]?(?:export-ignore|export-subst|text|eol|crlf|ident|filter|working-tree-encoding)(?=[=\s]|$)/;
export const changesExport = text => text.split(/\r?\n/)
  .some(line => !/^\s*#/.test(line) && exportAttribute.test(line.trim().replace(/^\S+/, '')));

// Every `.gitattributes` in a tree whose attributes can change exported bytes.
function exportAttributeFiles(git, tree) {
  const rows = new TextDecoder('utf-8', { fatal: true }).decode(git('ls-tree', '-r', '-z', '--full-tree', tree)).split('\0');
  return rows.map(row => /^\d+ blob ([a-f0-9]{40})\t(.*)$/.exec(row)).filter(entry => entry &&
    entry[2].split('/').at(-1) === '.gitattributes' && changesExport(git('cat-file', 'blob', entry[1]).toString('utf8')))
    .map(entry => entry[2]);
}

export function validateArchiveTree(git, tree, signedBuildFiles) {
  const rows = new TextDecoder('utf-8', { fatal: true }).decode(git('ls-tree', '-r', '-z', '--full-tree', tree)).split('\0');
  rows.pop();
  for (const row of rows) {
    const entry = /^100(?:644|755) blob ([a-f0-9]{40})\t(.*)$/.exec(row);
    if (!entry || !sourcePath(entry[2])) throw new DesignBlocked('Candidate tree contains an unsupported file type or name');
    const parts = entry[2].split('/');
    if (parts.includes('node_modules') || parts[0] === 'dist')
      throw new DesignBlocked('Candidate tree contains a reserved build output path');
    if (/^(?:package|tsconfig|jsconfig)\.json$/.test(parts.at(-1)) && !Object.hasOwn(signedBuildFiles, entry[2]))
      throw new DesignBlocked('Candidate tree contains an unpinned module or compiler configuration');
  }
  if (exportAttributeFiles(git, tree).length) throw new DesignBlocked('Candidate Git export attributes can change checkout content');
}

export function openRepository(state) {
  const dir = join(state, 'git');
  const env = { PATH: '/usr/bin:/bin', GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null',
    GIT_TERMINAL_PROMPT: '0', GIT_ALLOW_PROTOCOL: 'https', GIT_NO_REPLACE_OBJECTS: '1' };
  const gitAt = (cwd, args, extraEnv) => execFileSync('/usr/bin/git', ['-c', 'core.hooksPath=/dev/null', ...args],
    { env: { ...env, ...extraEnv }, cwd, encoding: 'buffer', stdio: ['ignore', 'pipe', 'pipe'],
      timeout: 60_000, maxBuffer: maxArchive });
  const git = (...args) => gitAt(existsSync(dir) ? dir : state, args);
  if (!existsSync(join(dir, 'HEAD'))) git('init', '--bare', dir);
  const remote = 'https://github.com/taskqorg/fleet.git';
  function read(...args) { return git(...args).toString('utf8').trim(); }
  function has(oid) {
    try { return read('cat-file', '-t', oid) === 'commit'; } catch { return false; }
  }
  function blob(head, path) {
    if (!sha(head) || !sourcePath(path)) throw new DesignBlocked('Unsupported path in a candidate input');
    const entry = git('--literal-pathspecs', 'ls-tree', '-z', '--full-tree', head, '--', path).toString('utf8');
    if (!entry) return null;
    const match = /^(100(?:644|755)) blob ([a-f0-9]{40})\t/.exec(entry);
    if (!match || entry.slice(match[0].length) !== path + '\0')
      throw new DesignBlocked('A candidate input is outside the supported regular Git tree');
    return { mode: match[1], bytes: git('cat-file', 'blob', match[2]) };
  }
  return {
    dir,
    ensure({ base, head, kind, number, ref }, fetchSlot) {
      if (!sha(base) || !sha(head)) throw new VerificationWait('Invalid Git commit identity', 'git-commit-identity');
      const basePresent = has(base);
      if (basePresent && has(head)) return false;
      if (!fetchSlot) throw new VerificationWait('The provider commits are not available', 'git-commits-unavailable');
      const source = kind === 'merge_group' ? ref : 'refs/pull/' + number + '/head';
      const objects = join(dir, 'objects');
      fetchGitObjects(gitAt, fetchSlot, objects, remote, source, basePresent ? base : undefined);
      const env = { GIT_ALTERNATE_OBJECT_DIRECTORIES: JSON.stringify(objects) };
      for (const oid of [base, head]) {
        if (gitAt(fetchSlot, ['cat-file', '-t', oid], env).toString().trim() !== 'commit')
          throw new VerificationWait('The provider commits are not available', 'git-commits-unavailable');
      }
      return true;
    },
    fingerprint(head, path) {
      const file = blob(head, path);
      return file && file.mode + ':' + sha256(file.bytes);
    },
    diffBase({ base, head }) { return read('merge-base', base, head); },
    archive(head, signedBuildFiles) {
      if (!sha(head)) throw new VerificationWait('Invalid render commit', 'git-render-commit');
      validateArchiveTree(git, head, signedBuildFiles);
      return git('archive', '--format=tar', head);
    },
    measureInputs(head, recipes) {
      if (!sha(head)) throw new VerificationWait('Invalid recipe source revision', 'git-recipe-revision');
      const hashes = new Map();
      return recipes.map(({ scopeKey, inputs }) => {
        const changed = [], dependencies = [];
        let matched = 0;
        for (const { path, sha256 } of inputs) {
          if (!sourcePath(path) || !/^[a-f0-9]{64}$/.test(sha256))
            throw new VerificationWait('A selected recipe input could not be measured', 'git-recipe-input');
          if (path.startsWith('node_modules/')) {
            dependencies.push({ path, sha256 });
            continue;
          }
          if (!hashes.has(path)) {
            const file = blob(head, path);
            hashes.set(path, file ? createHash('sha256').update(file.bytes).digest('hex') : null);
          }
          if (hashes.get(path) === sha256) matched++;
          else changed.push(path);
        }
        return { scopeKey, matched, changed, dependencies };
      });
    },
    // Files outside the rendered-app prefixes that the app imports at this head (static import walk).
    async appImports(head) {
      if (!sha(head)) throw new VerificationWait('Invalid import graph revision', 'git-import-revision');
      // Every candidate passes here, so a nonvisual `.gitattributes` is held to attributes that leave exported bytes
      // alone: one that can change them needs design review (T-FLT-1136).
      const attributes = exportAttributeFiles(git, head);
      if (attributes.length) throw new DesignBlocked('Design review needed: Git attributes can change exported bytes: ' + attributes.join(', '));
      const files = new TextDecoder('utf-8', { fatal: true }).decode(git('ls-tree', '-r', '-z', '--name-only', '--full-tree', head))
        .split('\0').filter(sourcePath);
      // A source esbuild cannot parse hides its imports: the change needs design review, naming the file.
      try { return [...await appImports(files, path => blob(head, path)?.bytes.toString('utf8'))].sort(); }
      catch (error) { throw error instanceof UnparsedSource ? new DesignBlocked(error.message) : error; }
    },
    groupChain({ base, head }) {
      const forks = read('merge-base', base, head);
      if (forks !== base) throw new VerificationWait('The queue candidate is not based on current Fleet main', 'git-queue-base');
      const lines = read('log', '--format=%H %P', '--first-parent', '--no-show-signature', base + '..' + head);
      const chain = lines ? lines.split('\n').map(line => line.split(' ')) : [];
      if (!chain.length || chain.some((row, i) => row.length !== 3 || !row.every(sha) ||
          row[1] !== (chain[i + 1]?.[0] ?? base))) throw new VerificationWait('The queue merge chain is incomplete', 'git-queue-chain');
      return chain.map(([commit, parent, original]) => ({ commit, parent, original }));
    },
  };
}
