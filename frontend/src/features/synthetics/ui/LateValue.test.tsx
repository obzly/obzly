import { renderToString } from 'react-dom/server';
import { describe, expect, it } from 'vitest';

import { LateValue } from './parts';

describe('LateValue', () => {
  it('shows "…" while loading, a dash when it failed, the value once there', () => {
    const loading = renderToString(<LateValue state="loading">250 ms</LateValue>);
    expect(loading).toContain('…');
    expect(loading).toContain('aria-busy="true"');
    expect(loading).not.toContain('250 ms');

    const failed = renderToString(<LateValue state="failed">250 ms</LateValue>);
    expect(failed).toContain('—');
    expect(failed).not.toContain('250 ms');

    expect(renderToString(<LateValue>250 ms</LateValue>)).toBe('250 ms');
  });
});
