// Copies the repository's documentation (../docs/*.md, ../docs/spikes/*.md) into src/content/docs/docs/ as Starlight pages:
// a title from the first heading (which is then left out of the body, Starlight prints the title), links between the
// documents pointed at the site's pages, and links to other files of the repository pointed at the repository on GitHub.
// The copies are build output (git ignores them); the markdown in docs/ stays the only source.
import { cpSync, mkdirSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { dirname, join, posix } from 'node:path';
import { fileURLToPath } from 'node:url';
import { base, repo } from '../site.config.mjs';

const root = join(dirname(fileURLToPath(import.meta.url)), '..', '..');
const docs = join(root, 'docs');
const out = join(dirname(fileURLToPath(import.meta.url)), '..', 'src', 'content', 'docs', 'docs');

rmSync(out, { recursive: true, force: true });
// The pictures the documents show, beside the pages, so that the site builds them.
cpSync(join(docs, 'assets'), join(out, 'assets'), { recursive: true });

const pages = []; // paths relative to docs/, without .md
for (const e of readdirSync(docs, { withFileTypes: true })) {
  if (e.isFile() && e.name.endsWith('.md')) pages.push(e.name.slice(0, -3));
  if (e.isDirectory() && e.name === 'spikes') {
    for (const s of readdirSync(join(docs, e.name))) if (s.endsWith('.md')) pages.push(`${e.name}/${s.slice(0, -3)}`);
  }
}

// Where a link from the document at `from` (relative to docs/, e.g. "usage" or "spikes/microvm") to `target` ends up.
function rewrite(from, target) {
  if (/^([a-z][a-z0-9+.-]*:|#|\/)/i.test(target)) return target; // absolute, mail, anchor
  if (target.startsWith('./assets/')) return target; // a picture, copied above
  const [path, hash = ''] = target.split('#');
  const resolved = posix.normalize(posix.join(posix.dirname(`docs/${from}.md`), path)); // relative to the repository root
  const anchor = hash ? `#${hash}` : '';
  const m = /^docs\/(.+)\.md$/.exec(resolved);
  if (m && pages.includes(m[1])) return `${base}/docs/${m[1]}/${anchor}`;
  if (resolved.startsWith('..')) return target;
  return `${repo}/blob/main/${resolved}${anchor}`;
}

for (const page of pages) {
  let body = readFileSync(join(docs, `${page}.md`), 'utf8');
  const h1 = /^# (.+)\n/m.exec(body);
  const title = h1 ? h1[1].replace(/`/g, '').trim() : page;
  if (h1) body = body.replace(h1[0], '');
  // inline links and images, outside code fences
  let fenced = false;
  body = body
    .split('\n')
    .map((line) => {
      if (/^\s*(```|~~~)/.test(line)) fenced = !fenced;
      return fenced ? line : line.replace(/(!\[[^\]]*\]\()assets\//g, '$1./assets/').replace(/(\]\()([^)\s]+)(\))/g, (_, a, t, c) => a + rewrite(page, t) + c);
    })
    .join('\n');
  const file = join(out, `${page}.md`);
  mkdirSync(dirname(file), { recursive: true });
  writeFileSync(file, `---\ntitle: ${JSON.stringify(title)}\n---\n\n${body}`);
}
console.log(`sync-docs: ${pages.length} pages`);
