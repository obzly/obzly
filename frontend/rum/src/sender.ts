export interface RumEvent {
  t: 'view' | 'vitals' | 'error' | 'request' | 'leave';
  at: number;
  vid: string;
  path: string;
  [field: string]: string | number | undefined;
}

interface Queued {
  sid: string;
  json: string;
  bytes: number;
  rank: number;
}

export interface Sender {
  push: (sid: string, event: RumEvent) => void;
  /** Sends now. `leaving` also sends beside a batch still in flight: there may be no later. */
  flush: (leaving?: boolean) => void;
  clear: () => void;
}

export interface SenderOptions {
  url: string;
  release?: string;
  fetch: typeof fetch;
  /** The server refused this page for good, or can't be reached. */
  onStop: () => void;
}

const MAX_EVENTS = 50;
const MAX_QUEUED = 200;
// Browsers allow a page 64 KB of keepalive requests at a time, and Chrome counts
// its sendBeacon too: at least half stays the page's own. One batch and another
// sent while leaving fit together. No event may be larger than what may fly.
const MAX_BATCH_BYTES = 15_000;
const MAX_FLYING_BYTES = 30_000;
// What goes last when there isn't room for everything: a page can have many of these.
const LAST = ['request', 'error'];
const SEND_EVERY_MS = 5_000;
const DEFAULT_WAIT_S = 30;
const MAX_WAIT_S = 300;
const MAX_FAILURES = 3;

export const createSender = (options: SenderOptions): Sender => {
  let queue: Queued[] = [];
  let timer: ReturnType<typeof setTimeout> | undefined;
  let flyingBytes = 0;
  let waiting = false;
  let failures = 0;
  // clear() makes answers to older requests count for nothing.
  let generation = 0;

  const clear = () => {
    generation++;
    clearTimeout(timer);
    timer = undefined;
    queue = [];
    flyingBytes = 0;
    waiting = false;
  };

  const stop = () => {
    clear();
    options.onStop();
  };

  const schedule = () => {
    if (!queue.length || timer !== undefined || waiting) return;
    timer = setTimeout(() => {
      timer = undefined;
      flush();
    }, SEND_EVERY_MS);
  };

  const wait = (seconds: number, then: () => void) => {
    const mine = generation;
    waiting = true;
    setTimeout(() => {
      if (mine !== generation) return;
      waiting = false;
      then();
    }, seconds * 1000);
  };

  const answered = (batch: Queued[], isRetry: boolean, status: number, retryAfter: number) => {
    if (status >= 200 && status < 300) {
      failures = 0;
    } else if (status === 429 || status === 503) {
      if (retryAfter > MAX_WAIT_S) return stop();
      if (!waiting) wait(retryAfter, isRetry ? schedule : () => post(batch, true));
      return;
    } else if ((status >= 400 && status < 500) || ++failures >= MAX_FAILURES) {
      return stop();
    }
    schedule();
  };

  const post = (batch: Queued[], isRetry: boolean) => {
    const mine = generation;
    const bytes = batch.reduce((sum, item) => sum + item.bytes, 0);
    flyingBytes += bytes;
    const done = (status: number, retryAfter: number) => {
      if (mine !== generation) return;
      flyingBytes -= bytes;
      answered(batch, isRetry, status, retryAfter);
    };
    const release = options.release ? `,"rel":${JSON.stringify(options.release)}` : '';
    const events = batch.map((item) => item.json).join();
    // In a promise, because a page's own fetch wrapper may throw right away.
    new Promise<Response>((resolve) =>
      resolve(
        options.fetch(options.url, {
          method: 'POST',
          // A string body is sent as text/plain, which needs no preflight.
          body: `{"v":1,"now":${Date.now()},"sid":"${batch[0].sid}"${release},"events":[${events}]}`,
          keepalive: true,
          credentials: 'omit',
          // The page's address may hold a query string: only its origin goes along.
          referrerPolicy: 'strict-origin',
          priority: 'low',
        }),
      ),
    )
      .then(
        (response) =>
          done(
            response.status,
            Math.max(1, Number(response.headers.get('Retry-After')) || DEFAULT_WAIT_S),
          ),
        () => done(0, 0),
      )
      .catch(() => {});
  };

  const takeBatch = (budget: number): Queued[] => {
    let count = 0;
    let bytes = 0;
    while (
      count < Math.min(queue.length, MAX_EVENTS) &&
      queue[count].sid === queue[0].sid &&
      (count === 0 || bytes + queue[count].bytes <= MAX_BATCH_BYTES) &&
      bytes + queue[count].bytes <= budget
    ) {
      bytes += queue[count++].bytes;
    }
    return queue.splice(0, count);
  };

  const flush = (leaving = false) => {
    if (waiting || (flyingBytes && !leaving)) return;
    // Offline: kept (up to MAX_QUEUED) until the next try.
    if (navigator.onLine === false) return schedule();
    clearTimeout(timer);
    timer = undefined;
    if (leaving) queue.sort((a, b) => a.rank - b.rank);
    do {
      const batch = takeBatch(MAX_FLYING_BYTES - flyingBytes);
      if (!batch.length) break;
      post(batch, false);
    } while (leaving);
  };

  return {
    push: (sid, event) => {
      if (queue.length >= MAX_QUEUED) return;
      const json = JSON.stringify(event);
      queue.push({
        sid,
        json,
        bytes: new TextEncoder().encode(json).length,
        rank: LAST.indexOf(event.t),
      });
      if (queue.length >= MAX_EVENTS) flush();
      else schedule();
    },
    flush,
    clear,
  };
};
