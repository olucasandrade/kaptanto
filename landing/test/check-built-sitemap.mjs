import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const source = readFileSync("public/sitemap.xml", "utf8");
assert.equal(readFileSync("dist/sitemap.xml", "utf8"), source);

for (const [, url] of source.matchAll(/<loc>([^<]+)<\/loc>/g)) {
  const path = new URL(url).pathname;
  if (path === "/") continue; // The Worker serves / to handle legacy query redirects.
  const html = readFileSync(`dist${path}index.html`, "utf8");
  assert.match(html, /<h1[\s>]/);
  assert.ok(html.includes(`rel="canonical" href="${url}"`), url);
}
