import { describe, expect, it } from 'vitest';

import { columnTitle } from './columnTitle';

const lines = (value: number) => `${value} lines`;

describe('columnTitle', () => {
  it('lists the parts of the total, biggest first, without empty ones', () => {
    const parts = [
      { label: 'web', value: 20 },
      { label: 'jobs', value: 0 },
      { label: 'checkout', value: 300 },
    ];
    expect(columnTitle('Dec 28', parts, lines)).toBe(
      'Dec 28: 320 lines\ncheckout: 300 lines\nweb: 20 lines',
    );
  });

  it('gives one part as the total only', () => {
    expect(columnTitle('Dec 28', [{ label: 'web', value: 5 }], lines)).toBe('Dec 28: 5 lines');
  });

  it('sums up what does not fit', () => {
    const parts = [5, 4, 3, 2].map((value) => ({ label: `s${value}`, value }));
    expect(columnTitle('Dec 28', parts, lines, 2)).toBe(
      'Dec 28: 14 lines\ns5: 5 lines\ns4: 4 lines\nand 2 more: 5 lines',
    );
  });
});
