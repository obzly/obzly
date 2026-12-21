// Writes a brotli (.br) and a gzip (.gz) copy next to each text file of the
// frontend build, once at image build time, so the server sends them instead
// of gzipping every response again (backend/cmd/frontend_static.go).
// Node's own zlib only: no dependencies.
//
//   node scripts/precompress-frontend.mjs frontend/dist
import { readdirSync, readFileSync, statSync, utimesSync, writeFileSync } from 'node:fs';
import { extname, join, relative } from 'node:path';
import { brotliCompressSync, constants, gzipSync } from 'node:zlib';

const root = process.argv[2];
if (!root) {
  console.error('usage: node precompress-frontend.mjs <build dir>');
  process.exit(1);
}

const compressible = new Set([
  '.js', '.mjs', '.css', '.html', '.json', '.svg', '.txt', '.xml', '.map', '.wasm', '.webmanifest', '.ico',
]);
// Smaller files gain nothing worth a second request path.
const minBytes = 1024;
// runtime-config.js is written when the container starts: a copy would be stale.
const skipped = new Set(['runtime-config.js']);

let files = 0;
let rawBytes = 0;
let brBytes = 0;
let gzBytes = 0;

const walk = (dir) => {
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) {
      walk(path);
      continue;
    }
    if (!entry.isFile() || skipped.has(relative(root, path)) || !compressible.has(extname(entry.name))) {
      continue;
    }
    const content = readFileSync(path);
    if (content.length < minBytes) {
      continue;
    }
    const { mtime } = statSync(path);
    const copies = {
      '.br': brotliCompressSync(content, {
        params: {
          [constants.BROTLI_PARAM_QUALITY]: constants.BROTLI_MAX_QUALITY,
          [constants.BROTLI_PARAM_MODE]: constants.BROTLI_MODE_TEXT,
          [constants.BROTLI_PARAM_SIZE_HINT]: content.length,
        },
      }),
      '.gz': gzipSync(content, { level: constants.Z_BEST_COMPRESSION }),
    };
    files++;
    rawBytes += content.length;
    for (const [suffix, compressed] of Object.entries(copies)) {
      // Not worth sending compressed: the server falls back to the file itself.
      if (compressed.length >= content.length * 0.9) {
        continue;
      }
      writeFileSync(path + suffix, compressed);
      // Same time as the file: the server ignores a copy older than its file.
      utimesSync(path + suffix, mtime, mtime);
      if (suffix === '.br') {
        brBytes += compressed.length;
      } else {
        gzBytes += compressed.length;
      }
    }
  }
};

walk(root);
console.log(`precompressed ${files} files: ${rawBytes} bytes, brotli ${brBytes}, gzip ${gzBytes}`);
