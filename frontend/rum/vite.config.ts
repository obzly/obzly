import { defineConfig } from 'vite';

// The browser script for real user monitoring: one classic script that runs on
// other people's sites, so it's built on its own and never shares chunks with
// the UI. The path is part of every snippet: a breaking change gets /v2/.
const banner = `/*!
 * Obzly browser script (https://github.com/obzly/obzly)
 * Copyright 2025-2026 Obzly contributors. Licensed under the Apache License, Version 2.0.
 * Includes web-vitals, Copyright 2020 Google LLC, licensed under the Apache License, Version 2.0.
 * https://www.apache.org/licenses/LICENSE-2.0
 */`;

export default defineConfig({
  root: import.meta.dirname,
  publicDir: false,
  build: {
    outDir: '../dist/rum/v1',
    emptyOutDir: true,
    // Newer syntax would be an error on the page of anyone with an older browser.
    target: 'es2018',
    lib: {
      entry: 'src/index.ts',
      formats: ['iife'],
      name: 'obzlyRumScript',
      fileName: () => 'obzly-rum.js',
    },
    // Strict: only then does Safari drop its functions from the stack (src/network.ts).
    rolldownOptions: { output: { postBanner: banner, strict: true } },
  },
});
