import { describe, expect, it } from 'vitest';

import { type Point, lonePoints } from './lonePoints';

const series = (...values: (number | null)[]): Point[] => values.map((value, i) => [i, value]);

describe('lonePoints', () => {
  it('finds measured points without a measured neighbour, at the ends too', () => {
    expect(lonePoints(series(161, null, 0, null, 5, 6, null, 9))).toEqual([
      [0, 161],
      [2, 0],
      [7, 9],
    ]);
    expect(lonePoints(series(161))).toEqual([[0, 161]]);
  });

  it('leaves what the line shows alone', () => {
    expect(lonePoints(series(1, 2, null, 3, 4))).toEqual([]);
    expect(lonePoints(series(null, null))).toEqual([]);
  });
});
