import { describe, expect, it } from 'vitest';

import { mcpFailureLabel } from './mcpUsage';

describe('mcpFailureLabel', () => {
  it('names each failure kind', () => {
    expect(mcpFailureLabel('timeout')).toBe('Took longer than the tool time limit');
    expect(mcpFailureLabel('site_502')).toBe('The Site answered 502');
    expect(mcpFailureLabel('refused')).toContain('toolsets');
    expect(mcpFailureLabel('something_new')).toBe('something_new');
  });
});
