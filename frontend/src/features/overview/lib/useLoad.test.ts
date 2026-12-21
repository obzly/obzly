import { describe, expect, it } from 'vitest';

import { combineLoaded } from './useLoad';

describe('combineLoaded', () => {
  const sum = (a: number, b: number) => a + b;

  it('builds once every load has answered', () => {
    expect(
      combineLoaded(
        [
          { data: 1, loading: false },
          { data: 2, loading: false },
        ],
        sum,
      ),
    ).toEqual({
      data: 3,
      loading: false,
    });
    expect(combineLoaded([{ data: 1, loading: false }, { loading: true }], sum)).toEqual({
      loading: true,
    });
  });

  it('fails when any load failed', () => {
    expect(
      combineLoaded(
        [
          { data: 1, loading: false },
          { error: 'HTTP 500', loading: false },
        ],
        sum,
      ),
    ).toEqual({ error: 'HTTP 500', loading: false });
  });

  it('keeps the last answer on screen while reloading', () => {
    expect(
      combineLoaded(
        [
          { data: 1, loading: true },
          { data: 2, loading: false },
        ],
        sum,
      ),
    ).toEqual({
      data: 3,
      loading: true,
    });
  });
});
