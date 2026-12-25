import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { createSender } from './sender';
import type { RumEvent } from './sender';

const SID = 'a'.repeat(32);

interface Sent {
  body: { now: number; sid: string; rel?: string; events: RumEvent[] };
  init: RequestInit;
  answer: (status: number, retryAfter?: string) => Promise<void>;
  fail: () => Promise<void>;
}

const setUp = (release?: string) => {
  const sent: Sent[] = [];
  const onStop = vi.fn();
  const settle = async () => {
    for (let i = 0; i < 5; i++) await Promise.resolve();
  };
  const sender = createSender({
    url: 'https://obzly.example.com/v1/rum?key=obz_rum_x',
    release,
    onStop,
    fetch: ((_url: string, init: RequestInit) =>
      new Promise((resolve, reject) => {
        sent.push({
          body: JSON.parse(init.body as string),
          init,
          answer: (status, retryAfter) => {
            resolve(
              new Response(null, {
                status,
                headers: retryAfter ? { 'Retry-After': retryAfter } : {},
              }),
            );
            return settle();
          },
          fail: () => {
            reject(new TypeError('Failed to fetch'));
            return settle();
          },
        });
      })) as unknown as typeof fetch,
  });
  return { sent, onStop, sender };
};

const event = (msg = 'x'): RumEvent => ({
  t: 'error',
  at: Date.now(),
  vid: 'b'.repeat(16),
  path: '/',
  msg,
});

describe('createSender', () => {
  beforeEach(() => {
    vi.useFakeTimers({ now: 1_800_000_000_000 });
    vi.stubGlobal('navigator', { onLine: true });
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('groups events for five seconds, without headers or credentials', () => {
    const { sent, sender } = setUp('v1.2.3');
    sender.push(SID, event());
    sender.push(SID, event());
    expect(sent).toHaveLength(0);
    vi.advanceTimersByTime(5000);
    expect(sent).toHaveLength(1);
    expect(sent[0].body).toMatchObject({ v: 1, now: Date.now(), sid: SID, rel: 'v1.2.3' });
    expect(sent[0].body.events).toHaveLength(2);
    expect(sent[0].init).toMatchObject({ credentials: 'omit', keepalive: true });
    expect(sent[0].init.headers).toBeUndefined();
  });

  it('sends one batch at a time, of at most 50 events', async () => {
    const { sent, sender } = setUp();
    for (let i = 0; i < 120; i++) sender.push(SID, event());
    vi.advanceTimersByTime(60_000);
    expect(sent.map(({ body }) => body.events.length)).toEqual([50]);
    await sent[0].answer(204);
    vi.advanceTimersByTime(5000);
    expect(sent.map(({ body }) => body.events.length)).toEqual([50, 50]);
  });

  it('never mixes two sessions', () => {
    const { sent, sender } = setUp();
    sender.push(SID, event());
    sender.push('c'.repeat(32), event());
    sender.flush(true);
    expect(sent.map(({ body }) => body.sid)).toEqual([SID, 'c'.repeat(32)]);
  });

  it('leaves the page half of the 64 KB browsers allow for keepalive', () => {
    const { sent, sender } = setUp();
    for (let i = 0; i < 20; i++) sender.push(SID, event('é'.repeat(2000)));
    sender.flush();
    sender.flush(true);
    const total = sent.reduce(
      (sum, { init }) => sum + new TextEncoder().encode(init.body as string).length,
      0,
    );
    expect(sent.length).toBeGreaterThan(1);
    expect(total).toBeLessThan(32 * 1024);
  });

  it('sends views, vitals and leave first when the page is left, errors last', () => {
    const { sent, sender } = setUp();
    const push = (t: RumEvent['t'], size: number) =>
      sender.push(SID, { ...event('x'.repeat(size)), t });
    push('view', 10);
    for (let i = 0; i < 20; i++) push('error', 2500);
    for (let i = 0; i < 3; i++) push('request', 10);
    push('leave', 10);
    push('vitals', 10);
    sender.flush(true);
    const types = sent.flatMap(({ body }) => body.events.map(({ t }) => t));
    expect(types.slice(0, 6)).toEqual(['view', 'leave', 'vitals', 'request', 'request', 'request']);
    expect(types.slice(6).length).toBeGreaterThan(8);
    expect(new Set(types.slice(6))).toEqual(new Set(['error']));
  });

  it('still sends the largest event there can be', () => {
    const { sent, sender } = setUp();
    // Every character as \\u0001: a name, message and stack at their limits, and a path.
    sender.push(SID, event('\u0001'.repeat(100 + 1024 + 2048 + 512)));
    sender.flush(true);
    expect(sent).toHaveLength(1);
  });

  it("fails quietly when the page's own fetch throws", async () => {
    const onStop = vi.fn();
    const fetch = vi.fn(() => {
      throw new Error('blocked');
    });
    const sender = createSender({ url: 'https://obzly.example.com/v1/rum', fetch, onStop });
    for (let i = 1; i <= 3; i++) {
      expect(onStop).not.toHaveBeenCalled();
      sender.push(SID, event());
      await vi.advanceTimersByTimeAsync(5000);
      expect(fetch).toHaveBeenCalledTimes(i);
    }
    expect(onStop).toHaveBeenCalledOnce();
  });

  it('drops new events when 200 wait', async () => {
    const { sent, sender } = setUp();
    for (let i = 0; i < 1000; i++) sender.push(SID, event());
    let received = 0;
    for (let i = 0; i < 10 && sent[i]; i++) {
      received += sent[i].body.events.length;
      await sent[i].answer(204);
      vi.advanceTimersByTime(5000);
    }
    expect(received).toBe(250);
  });

  it.each([429, 503])('tries once more after %i, when the server says', async (status) => {
    const { sent, sender, onStop } = setUp();
    sender.push(SID, event('first'));
    sender.flush();
    await sent[0].answer(status, '20');
    sender.push(SID, event('second'));
    vi.advanceTimersByTime(19_999);
    sender.flush(true);
    expect(sent).toHaveLength(1);
    vi.advanceTimersByTime(1);
    expect(sent).toHaveLength(2);
    expect(sent[1].body.events[0].msg).toBe('first');
    // The time of sending is the retry's, or the server would date the event wrong.
    expect(sent[1].body.now - sent[0].body.now).toBe(20_000);

    await sent[1].answer(status, '20');
    vi.advanceTimersByTime(25_000);
    expect(sent).toHaveLength(3);
    expect(sent[2].body.events[0].msg).toBe('second');
    expect(onStop).not.toHaveBeenCalled();
  });

  it('stops when told to wait for longer than a page lives', async () => {
    const { sent, sender, onStop } = setUp();
    sender.push(SID, event());
    sender.flush();
    await sent[0].answer(429, '3600');
    expect(onStop).toHaveBeenCalledOnce();
    vi.advanceTimersByTime(4_000_000);
    expect(sent).toHaveLength(1);
  });

  it.each([400, 401, 413, 415])('stops for the page after %i', async (status) => {
    const { sent, sender, onStop } = setUp();
    sender.push(SID, event());
    sender.flush();
    sender.push(SID, event());
    await sent[0].answer(status);
    vi.advanceTimersByTime(60_000);
    expect(onStop).toHaveBeenCalledOnce();
    expect(sent).toHaveLength(1);
  });

  it('drops a failed batch, and stops after three in a row', async () => {
    const { sent, sender, onStop } = setUp();
    for (let i = 0; i < 3; i++) {
      expect(onStop).not.toHaveBeenCalled();
      sender.push(SID, event(String(i)));
      sender.flush();
      expect(sent[i].body.events.map(({ msg }) => msg)).toEqual([String(i)]);
      await sent[i].fail();
    }
    expect(onStop).toHaveBeenCalledOnce();
  });

  it('waits while the browser is offline', () => {
    const { sent, sender } = setUp();
    vi.stubGlobal('navigator', { onLine: false });
    sender.push(SID, event());
    vi.advanceTimersByTime(60_000);
    expect(sent).toHaveLength(0);
    vi.stubGlobal('navigator', { onLine: true });
    vi.advanceTimersByTime(5000);
    expect(sent).toHaveLength(1);
  });

  it('forgets everything when cleared', async () => {
    const { sent, sender } = setUp();
    sender.push(SID, event());
    sender.flush();
    sender.push(SID, event());
    sender.clear();
    await sent[0].answer(503, '1');
    vi.advanceTimersByTime(60_000);
    expect(sent).toHaveLength(1);
  });
});
