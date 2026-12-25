import { defineConfig } from 'vitest/config';

// Unit tests only; e2e/ and rum/test/ are Playwright's (npm run test:e2e, test:rum).
export default defineConfig({
  test: { include: ['src/**/*.test.{ts,tsx}', 'rum/src/**/*.test.ts'] },
});
