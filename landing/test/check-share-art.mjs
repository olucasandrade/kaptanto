import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { readFile } from "node:fs/promises";

const fromLanding = (path) => new URL(`../${path}`, import.meta.url);
const manifest = JSON.parse(
  await readFile(fromLanding("src/data/share-cards.json"), "utf8"),
);
const docs = await readFile(fromLanding("src/data/docs.ts"), "utf8");
const guideKeys = [...docs.matchAll(/slug: "([^"]+)"/g)].map(
  (match) => match[1],
);
assert.deepEqual(
  Object.keys(manifest).sort(),
  ["home", "docs", ...guideKeys].sort(),
);

const fingerprints = new Set();
for (const { path, alt } of Object.values(manifest)) {
  const png = await readFile(fromLanding("dist" + path));
  assert.equal(png.subarray(1, 4).toString(), "PNG", path);
  assert.equal(png.readUInt32BE(16), 1200, path);
  assert.equal(png.readUInt32BE(20), 630, path);
  // The old two-color stripe was 3.2 KB. Catch it and empty renders.
  assert.ok(png.length > 8_000 && png.length < 300_000, path);
  const digest = createHash("sha256").update(png).digest("hex").slice(0, 12);
  assert.ok(path.endsWith(`.${digest}.png`), path);
  assert.ok(!fingerprints.has(digest), path);
  assert.ok(alt.trim(), path);
  fingerprints.add(digest);
}
const legacy = await readFile(fromLanding("dist/og-image.png"));
const home = await readFile(fromLanding("dist" + manifest.home.path));
assert.deepEqual(legacy, home, "Legacy image URL must serve the home card");
