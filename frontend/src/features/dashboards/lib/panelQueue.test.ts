import { describe, expect, it } from 'vitest';

import { createPanelQueue } from './panelQueue';

const deferred = () => {
  let resolve!: () => void;
  const promise = new Promise<void>((r) => (resolve = r));
  return { promise, resolve };
};

const flush = () => new Promise((resolve) => setTimeout(resolve, 0));

describe('createPanelQueue', () => {
  it('runs at most limit panel queries at a time', async () => {
    const queue = createPanelQueue(4);
    let running = 0;
    let peak = 0;
    const gates = Array.from({ length: 12 }, deferred);
    const all = gates.map((gate) =>
      queue.run(async () => {
        running++;
        peak = Math.max(peak, running);
        await gate.promise;
        running--;
      }, new AbortController().signal),
    );
    await flush();
    expect(running).toBe(4);
    for (const gate of gates) {
      gate.resolve();
      await flush();
    }
    await Promise.all(all);
    expect(peak).toBe(4);
  });

  it('starts panels on screen before panels scrolled out of view', async () => {
    const queue = createPanelQueue(2);
    const started: string[] = [];
    const gate = deferred();
    const panel = (name: string, visible: boolean) =>
      queue.run(
        async () => {
          started.push(name);
          await gate.promise;
        },
        new AbortController().signal,
        () => visible,
      );
    // Mounted top to bottom, but only the last three are in view.
    const all = [
      panel('off-1', false),
      panel('off-2', false),
      panel('off-3', false),
      panel('on-1', true),
      panel('on-2', true),
      panel('on-3', true),
    ];
    await flush();
    expect(started).toEqual(['on-1', 'on-2']);
    gate.resolve();
    await Promise.all(all);
    expect(started).toEqual(['on-1', 'on-2', 'on-3', 'off-1', 'off-2', 'off-3']);
  });

  it('drops a waiting panel when its query is cancelled', async () => {
    const queue = createPanelQueue(1);
    const gate = deferred();
    const first = queue.run(() => gate.promise, new AbortController().signal);
    const controller = new AbortController();
    let ran = false;
    const second = queue.run(async () => {
      ran = true;
    }, controller.signal);
    controller.abort();
    await expect(second).rejects.toMatchObject({ name: 'AbortError' });
    gate.resolve();
    await first;
    await flush();
    expect(ran).toBe(false);
    // The slot is free again.
    await expect(queue.run(async () => 'ok', new AbortController().signal)).resolves.toBe('ok');
  });

  it('frees the slot when a query fails', async () => {
    const queue = createPanelQueue(1);
    await expect(
      queue.run(() => Promise.reject(new Error('boom')), new AbortController().signal),
    ).rejects.toThrow('boom');
    await expect(queue.run(async () => 1, new AbortController().signal)).resolves.toBe(1);
  });
});
