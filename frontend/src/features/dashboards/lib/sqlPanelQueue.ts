import { isBusyError } from '../../../shared/api/ndjsonStream';

// A SQL panel opens its own DuckDB sandbox on the Site, which loads the panel's whole range
// before the query runs. A tab of them at once outruns the Site's memory gate, which waits 10 s
// for room and then refuses (429). So they run a few at a time, and a refused one tries again.

export const MAX_RUNNING_SQL_PANELS = 2;
export const BUSY_RETRY_DELAYS_MS = [2_000, 5_000, 10_000];

let running = 0;
const waiting: (() => void)[] = [];

const abortError = () => new DOMException('The panel query was cancelled', 'AbortError');

function acquire(signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.reject(abortError());
  if (running < MAX_RUNNING_SQL_PANELS) {
    running++;
    return Promise.resolve();
  }
  return new Promise((resolve, reject) => {
    const start = () => {
      signal.removeEventListener('abort', cancel);
      running++;
      resolve();
    };
    const cancel = () => {
      waiting.splice(waiting.indexOf(start), 1);
      reject(abortError());
    };
    waiting.push(start);
    signal.addEventListener('abort', cancel, { once: true });
  });
}

function release() {
  running--;
  waiting.shift()?.();
}

const sleep = (ms: number, signal: AbortSignal) =>
  new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', cancel);
      resolve();
    }, ms);
    const cancel = () => {
      clearTimeout(timer);
      reject(abortError());
    };
    signal.addEventListener('abort', cancel, { once: true });
  });

/** Runs a SQL panel's query once a slot is free, retrying while the Site is busy. */
export async function runSqlPanelQuery<T>(run: () => Promise<T>, signal: AbortSignal): Promise<T> {
  await acquire(signal);
  try {
    for (let attempt = 0; ; attempt++) {
      try {
        return await run();
      } catch (error) {
        if (!isBusyError(error) || attempt >= BUSY_RETRY_DELAYS_MS.length || signal.aborted) {
          throw error;
        }
        await sleep(BUSY_RETRY_DELAYS_MS[attempt], signal);
      }
    }
  } finally {
    release();
  }
}
