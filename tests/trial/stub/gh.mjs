#!/usr/bin/env node
// Stands in for GitHub behind `gh`: one repository the caller may push to, its pull requests in the file beside this one.
import {execFileSync} from 'node:child_process';
import {appendFileSync, existsSync, readFileSync, writeFileSync} from 'node:fs';
import {dirname, join} from 'node:path';

const here = dirname(process.argv[1]), store = join(here, 'pulls.json'), args = process.argv.slice(2);
appendFileSync(join(here, 'gh.log'), JSON.stringify(args) + '\n');
const pulls = existsSync(store) ? JSON.parse(readFileSync(store, 'utf8')) : [];
const field = name => args.find(a => a.startsWith(name + '='))?.slice(name.length + 1);
const answer = v => { console.log(typeof v === 'string' ? v : JSON.stringify(v)); process.exit(0); };
const path = args.find((a, i) => i > 0 && !a.startsWith('-') && !['--hostname', '--method', '-f', '-F'].includes(args[i - 1]));
const repo = 'trial/example';
if (args[0] === 'auth') answer('invented-token');
if (path === 'user') answer({login: 'trial-publisher'});
if (path === 'repos/' + repo) answer({full_name: repo, permissions: {push: true}});
if (path?.startsWith(`repos/${repo}/pulls`)) {
  if (!args.includes('POST')) answer(pulls.filter(p => decodeURIComponent(path).endsWith(':' + p.head.ref)));
  const ref = field('head');
  const sha = execFileSync('git', ['--git-dir', join(here, '../remote.git'), 'rev-parse', 'refs/heads/' + ref], {encoding: 'utf8'}).trim();
  const number = pulls.length + 1;
  pulls.push({number, title: field('title'), draft: true, state: 'open', html_url: `https://github.com/${repo}/pull/${number}`, head: {ref, sha}, base: {ref: field('base')}});
  writeFileSync(store, JSON.stringify(pulls));
  answer(pulls.at(-1));
}
console.error('gh stub: no answer for ' + args.join(' '));
process.exit(1);
