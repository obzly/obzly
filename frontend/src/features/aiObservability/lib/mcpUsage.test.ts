import { describe, expect, it } from 'vitest';

import { mcpFailureLabel } from './mcpUsage';

describe('mcpFailureLabel', () => {
  it('names each failure kind', () => {
    expect(mcpFailureLabel('timeout')).toBe('Took longer than the tool time limit');
    expect(mcpFailureLabel('site_502')).toBe('The Site answered 502');
    expect(mcpFailureLabel('scope')).toContain('toolsets');
    expect(mcpFailureLabel('refused')).toContain('arguments');
    for (const kind of [
      'bad_arguments',
      'missing_site',
      'missing_project',
      'query_id',
      'rate_limited',
      'too_large',
      'internal',
    ]) {
      expect(mcpFailureLabel(kind)).not.toBe(kind);
    }
    expect(mcpFailureLabel('something_new')).toBe('something_new');
  });
});
