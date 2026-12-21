import { describe, expect, it, vi } from 'vitest';

import { importWithReload, reloadOnceForNewBuild } from './lazyWithReload';

const memoryStorage = () => {
  const values = new Map<string, string>();
  return {
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => void values.set(key, value),
  };
};

describe('reloadOnceForNewBuild', () => {
  it('reloads once, then not again within 30 s, then again later', () => {
    const storage = memoryStorage();
    const reload = vi.fn();

    expect(reloadOnceForNewBuild(storage, reload, 1_000_000)).toBe(true);
    expect(reloadOnceForNewBuild(storage, reload, 1_010_000)).toBe(false);
    expect(reload).toHaveBeenCalledTimes(1);

    // A later upgrade gets its own reload.
    expect(reloadOnceForNewBuild(storage, reload, 1_040_000)).toBe(true);
    expect(reload).toHaveBeenCalledTimes(2);
  });

  it("doesn't reload when storage is blocked, so it can't loop", () => {
    const reload = vi.fn();
    const blocked = {
      getItem: () => {
        throw new Error('SecurityError');
      },
      setItem: () => {},
    };

    expect(reloadOnceForNewBuild(blocked, reload, 1)).toBe(false);
    expect(reload).not.toHaveBeenCalled();
  });
});

describe('importWithReload', () => {
  it('passes a successful import through', async () => {
    const reloadOnce = vi.fn(() => true);
    await expect(importWithReload(async () => 'module', reloadOnce)).resolves.toBe('module');
    expect(reloadOnce).not.toHaveBeenCalled();
  });

  it('rethrows when a reload was already tried', async () => {
    const failure = new Error('Failed to fetch dynamically imported module');
    await expect(
      importWithReload(
        () => Promise.reject(failure),
        () => false,
      ),
    ).rejects.toBe(failure);
  });

  it('reloads instead of failing on a missing chunk', async () => {
    const reloadOnce = vi.fn(() => true);
    const outcome = await Promise.race([
      importWithReload(() => Promise.reject(new Error('404')), reloadOnce).then(
        () => 'settled',
        () => 'rejected',
      ),
      new Promise((resolve) => setTimeout(() => resolve('pending'), 20)),
    ]);
    expect(outcome).toBe('pending');
    expect(reloadOnce).toHaveBeenCalledTimes(1);
  });
});
