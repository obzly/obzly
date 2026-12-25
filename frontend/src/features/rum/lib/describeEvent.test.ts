import { describe, expect, it } from 'vitest';

import type { RumSessionEvent } from '../../../entity/rum';
import { describeEvent, errorTitle, isFailedRequest } from './describeEvent';

const event = (overrides: Partial<RumSessionEvent>): RumSessionEvent => ({
  at: '2026-12-25T13:38:04Z',
  type: 'view',
  page: '/cart',
  message: null,
  name: null,
  group: null,
  method: null,
  url: null,
  status: null,
  durationMs: null,
  lcp: null,
  traceId: null,
  ...overrides,
});

describe('describeEvent', () => {
  it('describes a page, with its LCP when it was reported', () => {
    expect(describeEvent(event({ lcp: 4600 }))).toEqual({
      text: 'Opened /cart',
      note: 'LCP 4.6 s, poor',
      tone: 'bad',
    });
    expect(describeEvent(event({}))).toEqual({ text: 'Opened /cart', note: '', tone: 'neutral' });
  });

  it('tells a failed request from one without a status', () => {
    const request = { type: 'request', method: 'POST', url: '/api/pay' };
    expect(describeEvent(event({ ...request, status: 502, durationMs: 3900 }))).toEqual({
      text: 'POST /api/pay',
      note: '502 after 3.9 s',
      tone: 'bad',
    });
    expect(describeEvent(event({ ...request, status: 0, durationMs: 80 })).note).toBe(
      'failed after 80 ms',
    );
    expect(describeEvent(event(request))).toMatchObject({ note: '', tone: 'neutral' });
    expect([null, 0, 204, 399, 400].map(isFailedRequest)).toEqual([
      false,
      true,
      false,
      false,
      true,
    ]);
  });

  it('survives an error without text and a type it does not know', () => {
    expect(describeEvent(event({ type: 'error' })).text).toBe('Error');
    expect(describeEvent(event({ type: 'replay' })).text).toBe('replay');
  });
});

describe('errorTitle', () => {
  it('does not repeat the name', () => {
    expect(errorTitle({ name: 'TypeError', message: 'x is undefined' })).toBe(
      'TypeError: x is undefined',
    );
    expect(errorTitle({ name: 'TypeError', message: 'TypeError: x' })).toBe('TypeError: x');
    expect(errorTitle({ name: '', message: '' })).toBe('Error');
  });
});
