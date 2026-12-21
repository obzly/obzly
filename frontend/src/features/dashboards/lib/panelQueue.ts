// A dashboard opened with every panel querying at once queued them all on the Site and drew
// nothing until most had finished. Its panels share a few slots instead, and the panels on
// screen take a free slot before those scrolled out of view.

export const MAX_RUNNING_PANEL_QUERIES = 4;

export interface PanelQueue {
  /** Runs task once a slot is free; isVisible is asked each time a slot frees up. */
  run<T>(task: () => Promise<T>, signal: AbortSignal, isVisible?: () => boolean): Promise<T>;
}

interface Waiting {
  start: () => void;
  isVisible: () => boolean;
}

const abortError = () => new DOMException('The panel query was cancelled', 'AbortError');

export function createPanelQueue(limit = MAX_RUNNING_PANEL_QUERIES): PanelQueue {
  let running = 0;
  const waiting: Waiting[] = [];
  let pumpScheduled = false;

  const pump = () => {
    pumpScheduled = false;
    while (running < limit && waiting.length > 0) {
      const visible = waiting.findIndex((entry) => entry.isVisible());
      const [next] = waiting.splice(visible >= 0 ? visible : 0, 1);
      running++;
      next.start();
    }
  };

  // Panels mounted together queue up first, so the visible ones can go ahead of the rest.
  const schedulePump = () => {
    if (pumpScheduled) return;
    pumpScheduled = true;
    queueMicrotask(pump);
  };

  const acquire = (signal: AbortSignal, isVisible: () => boolean): Promise<void> =>
    new Promise((resolve, reject) => {
      if (signal.aborted) {
        reject(abortError());
        return;
      }
      const entry: Waiting = {
        start: () => {
          signal.removeEventListener('abort', cancel);
          resolve();
        },
        isVisible,
      };
      const cancel = () => {
        const index = waiting.indexOf(entry);
        if (index >= 0) waiting.splice(index, 1);
        reject(abortError());
      };
      waiting.push(entry);
      signal.addEventListener('abort', cancel, { once: true });
      schedulePump();
    });

  const release = () => {
    running--;
    schedulePump();
  };

  return {
    async run<T>(task: () => Promise<T>, signal: AbortSignal, isVisible = () => true): Promise<T> {
      await acquire(signal, isVisible);
      try {
        return await task();
      } finally {
        release();
      }
    },
  };
}
