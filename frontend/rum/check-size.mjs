// Fails the build when the browser script outgrows its limit: every visitor of
// a monitored site downloads it (docs/RUM.md).
import { readFileSync } from 'node:fs';
import { brotliCompressSync, gzipSync } from 'node:zlib';

const LIMIT = 12 * 1024;
const file = new URL('../dist/rum/v1/obzly-rum.js', import.meta.url);

const script = readFileSync(file);
const gzip = gzipSync(script, { level: 9 }).length;
console.log(
  `obzly-rum.js: ${script.length} bytes, gzip ${gzip} (limit ${LIMIT}), brotli ${brotliCompressSync(script).length}`,
);
if (gzip > LIMIT) {
  console.error('The browser script is over its size limit.');
  process.exit(1);
}
