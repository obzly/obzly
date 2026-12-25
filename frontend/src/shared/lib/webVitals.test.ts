import { describe, expect, it } from 'vitest';

import { rateVital } from './webVitals';

describe('rateVital', () => {
  it('is good up to the first limit and poor above the second', () => {
    expect([200, 201, 500, 501].map((value) => rateVital('inp', value))).toEqual([
      'good',
      'needs improvement',
      'needs improvement',
      'poor',
    ]);
    expect(rateVital('cls', 0)).toBe('good');
  });
});
