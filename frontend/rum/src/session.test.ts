import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { createSession, forgetSession, isSampled } from './session';

const MINUTE = 60_000;

const fakeStorage = (values: Record<string, string> = {}) => ({
  values,
  getItem: (key: string) => values[key] ?? null,
  setItem: (key: string, value: string) => void (values[key] = value),
  removeItem: (key: string) => void delete values[key],
});

describe('isSampled', () => {
  // The Go side's test uses the same id: fnv1a32 of it, worked out another way.
  it('puts a known session where the server does', () => {
    const sid = '0123456789abcdef0123456789abcdef';
    const bucket = [...sid].reduce(
      (hash, char) => Number((BigInt(hash ^ char.charCodeAt(0)) * 16777619n) % 4294967296n),
      2166136261,
    );
    const kept = ((bucket >>> 0) % 10_000) / 100;
    expect(isSampled(sid, Math.floor(kept))).toBe(false);
    expect(isSampled(sid, Math.floor(kept) + 1)).toBe(true);
  });

  it('keeps about the given share, and everything at 100', () => {
    let kept = 0;
    for (let i = 0; i < 20_000; i++) {
      const sid = (i * 7919).toString(16).padStart(32, '0');
      expect(isSampled(sid, 100)).toBe(true);
      if (isSampled(sid, 10)) kept++;
    }
    expect(Math.abs(kept - 2000)).toBeLessThan(200);
  });
});

describe('createSession', () => {
  beforeEach(() => {
    vi.useFakeTimers({ now: 1_800_000_000_000 });
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('is kept for the next page of the tab', () => {
    vi.stubGlobal('sessionStorage', fakeStorage());
    const first = createSession(true);
    expect(first.id()).toMatch(/^[\da-f]{32}$/);
    vi.advanceTimersByTime(29 * MINUTE);
    expect(createSession(true).id()).toBe(first.id());
  });

  it('ends after 30 idle minutes', () => {
    vi.stubGlobal('sessionStorage', fakeStorage());
    const session = createSession(true);
    const id = session.id();
    vi.advanceTimersByTime(30 * MINUTE + 1);
    expect(session.touch()).toBe(true);
    expect(session.id()).not.toBe(id);
  });

  it('ends after 4 hours of activity', () => {
    vi.stubGlobal('sessionStorage', fakeStorage());
    const session = createSession(true);
    const id = session.id();
    for (let i = 0; i < 24; i++) {
      vi.advanceTimersByTime(10 * MINUTE);
      expect(session.touch()).toBe(false);
    }
    vi.advanceTimersByTime(1);
    expect(session.touch()).toBe(true);
    expect(session.id()).not.toBe(id);
  });

  it('stays in memory when it must not be remembered', () => {
    const storage = fakeStorage();
    vi.stubGlobal('sessionStorage', storage);
    createSession(false).touch();
    expect(storage.values).toEqual({});
  });

  it('works when the browser blocks storage', () => {
    vi.stubGlobal('sessionStorage', {
      getItem: () => {
        throw new Error('denied');
      },
      setItem: () => {
        throw new Error('denied');
      },
      removeItem: () => {
        throw new Error('denied');
      },
    });
    const session = createSession(true);
    const id = session.id();
    expect(session.touch()).toBe(false);
    expect(session.id()).toBe(id);
    expect(forgetSession).not.toThrow();
  });

  it('is forgotten without having been read on this page', () => {
    const storage = fakeStorage();
    vi.stubGlobal('sessionStorage', storage);
    const before = createSession(true).id();
    forgetSession();
    expect(storage.values).toEqual({});
    expect(createSession(true).id()).not.toBe(before);
  });

  it.each(['nonsense', '{"id":"<script>","start":1,"last":1}', '[]', 'null'])(
    'ignores stored %s',
    (value) => {
      vi.stubGlobal('sessionStorage', fakeStorage({ obzly_rum: value }));
      expect(createSession(true).id()).toMatch(/^[\da-f]{32}$/);
    },
  );
});
