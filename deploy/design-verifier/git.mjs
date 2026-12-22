// Path and tree rules of the source a capture builds.
export const sourcePath = path => typeof path === 'string' && path.length < 512 && path.split('/').every(
  part => /^[A-Za-z0-9_.@+ -]{1,120}$/.test(part) && !['.', '..', '.git'].includes(part.toLowerCase()));

// Git attributes that change the bytes `git archive` exports: export-ignore and export-subst, text and end-of-line
// conversion, ident expansion, filter drivers and re-encoding. A line's first token is its pattern; `[attr]` macro
// definitions are read the same way.
const exportAttribute = /(?:^|\s)[-!]?(?:export-ignore|export-subst|text|eol|crlf|ident|filter|working-tree-encoding)(?=[=\s]|$)/;
const changesExport = text => text.split(/\r?\n/)
  .some(line => !/^\s*#/.test(line) && exportAttribute.test(line.trim().replace(/^\S+/, '')));

export function validateArchiveTree(git, tree, signedBuildFiles) {
  const rows = new TextDecoder('utf-8', { fatal: true }).decode(git('ls-tree', '-r', '-z', '--full-tree', tree)).split('\0');
  rows.pop();
  for (const row of rows) {
    const entry = /^100(?:644|755) blob ([a-f0-9]{40})\t(.*)$/.exec(row);
    if (!entry || !sourcePath(entry[2])) throw new Error('Candidate tree contains an unsupported file type or name');
    const parts = entry[2].split('/');
    if (parts.includes('node_modules') || parts[0] === 'dist')
      throw new Error('Candidate tree contains a reserved build output path');
    if (/^(?:package|tsconfig|jsconfig)\.json$/.test(parts.at(-1)) && !Object.hasOwn(signedBuildFiles, entry[2]))
      throw new Error('Candidate tree contains an unpinned module or compiler configuration');
    if (parts.at(-1) === '.gitattributes' && changesExport(git('cat-file', 'blob', entry[1]).toString('utf8')))
      throw new Error('Candidate Git export attributes can change checkout content');
  }
}
