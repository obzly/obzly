import { defineConfig } from '@playwright/test';

// The built browser script in real browsers, against local servers only
// (npm run test:rum). RUM_INSTALLED_BROWSERS=1 uses the Chrome and Firefox
// already on this machine instead of Playwright's own downloads.
const installed = process.env.RUM_INSTALLED_BROWSERS === '1';

export default defineConfig({
  testDir: './test',
  timeout: 30_000,
  fullyParallel: true,
  workers: 4,
  retries: 0,
  reporter: 'list',
  projects: [
    {
      name: 'chromium',
      use: {
        browserName: 'chromium',
        channel: installed ? 'chrome' : 'chromium',
        // Playwright turns the back/forward cache off, visitors don't.
        launchOptions: { ignoreDefaultArgs: ['--disable-back-forward-cache'] },
      },
    },
    {
      name: 'firefox',
      use: {
        browserName: 'firefox',
        channel: installed ? 'moz-firefox' : undefined,
        // As above: without it, back loads the page again from the HTTP cache.
        launchOptions: { firefoxUserPrefs: { 'fission.bfcacheInParent': true } },
      },
    },
  ],
});
