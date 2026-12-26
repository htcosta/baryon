// Fails when a page of the built site (dist/) points to a file of the site that does not exist: links, images, scripts and
// style sheets, with the site's base path. Addresses elsewhere are not followed.
import { existsSync, readFileSync, readdirSync, statSync } from 'node:fs';
import { dirname, join, posix } from 'node:path';
import { fileURLToPath } from 'node:url';
import { base } from '../site.config.mjs';

const dist = join(dirname(fileURLToPath(import.meta.url)), '..', 'dist');
const pages = [];
const walk = (d) => {
  for (const n of readdirSync(d)) {
    const p = join(d, n);
    if (statSync(p).isDirectory()) walk(p);
    else if (n.endsWith('.html')) pages.push(p);
  }
};
walk(dist);

const exists = (url) => {
  const rel = decodeURIComponent(url.slice(base.length)).replace(/^\//, '');
  const p = join(dist, rel);
  return existsSync(p) && (!statSync(p).isDirectory() || existsSync(join(p, 'index.html')));
};

let bad = 0;
for (const page of pages) {
  const html = readFileSync(page, 'utf8');
  const here = '/' + posix.relative(dist, page).replace(/index\.html$/, '');
  for (const m of html.matchAll(/\b(?:href|src)="([^"]+)"/g)) {
    let url = m[1].split('#')[0].split('?')[0];
    if (!url || /^([a-z][a-z0-9+.-]*:|\/\/)/i.test(url)) continue;
    if (!url.startsWith('/')) url = posix.join(base, here, url);
    if (url.startsWith(base + '/') || url === base) {
      if (!exists(url)) {
        console.error(`${posix.relative(dist, page)}: ${m[1]} does not exist`);
        bad++;
      }
    } else {
      console.error(`${posix.relative(dist, page)}: ${m[1]} is outside the site's base path ${base}`);
      bad++;
    }
  }
}
if (bad) process.exit(1);
console.log(`check-links: ${pages.length} pages, every address inside the site resolves`);
