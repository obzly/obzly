import { describe, expect, it } from 'vitest';

import { isTraceTarget, newTrace, traceIdOf } from './trace';

const hex = (text: string) =>
  Uint8Array.from(text.match(/../g) ?? [], (pair) => parseInt(pair, 16));

describe('newTrace', () => {
  it('derives the parent span from the trace id', () => {
    const trace = newTrace(() => hex('5b8aa5a2d2c872e8321cf37308d69df2'));
    expect(trace.header).toBe('00-5b8aa5a2d2c872e8321cf37308d69df2-34e8dfceabba0785-01');
    expect(trace.id).toBe('5b8aa5a2d2c872e8321cf37308d69df2');
  });

  it('makes another trace id when the parent would be all zero', () => {
    const ids = ['6f627a6c7972756d0000000000000001', '5b8aa5a2d2c872e8321cf37308d69df2'];
    expect(newTrace(() => hex(ids.shift() ?? '')).id).toBe('5b8aa5a2d2c872e8321cf37308d69df2');
  });
});

describe('traceIdOf', () => {
  it('reads a valid header only', () => {
    const id = '4bf92f3577b34da6a3ce929d0e0e4736';
    expect(traceIdOf(`00-${id}-00f067aa0ba902b7-01`)).toBe(id);
    expect(traceIdOf('00-123-456-01')).toBeUndefined();
  });
});

describe('isTraceTarget', () => {
  const listed = ['https://api.example.com', 'https://*.fabrikam.example'];
  it.each([
    ['https://shop.example.com', true],
    ['https://api.example.com', true],
    ['http://api.example.com', false],
    ['https://api.example.com.evil.example', false],
    ['https://a.b.fabrikam.example', true],
    ['https://fabrikam.example', false],
    ['https://evilfabrikam.example', false],
    ['http://a.fabrikam.example', false],
  ])('%s: %s', (origin, want) => {
    expect(isTraceTarget(origin, 'https://shop.example.com', listed)).toBe(want);
  });
});
