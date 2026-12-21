// Pages ask for the same GET from several components at once (the Overview asked for the
// project stats twice). Identical GETs in flight share one request, and an answer is reused
// for a moment. Both are dropped whenever the access token changes (sign-in, sign-out,
// another user, a renewal) and after any write, so nothing outlives the session or an edit.

export const GET_CACHE_TTL_MS = 500;
const MAX_CACHED = 100;

interface InFlight {
  promise: Promise<string>;
  controller: AbortController;
  // Callers still waiting; the request is cancelled when the last one with a signal leaves.
  waiters: number;
}

const inFlight = new Map<string, InFlight>();
const recent = new Map<string, { text: string; at: number }>();
let generation = 0;

const abortError = () => new DOMException('The request was cancelled', 'AbortError');

/** Forgets every shared and remembered answer. */
export const invalidateGetCache = (): void => {
  generation++;
  inFlight.clear();
  recent.clear();
};

/**
 * Loads key's body text once for every caller asking at the same time. Each caller's signal
 * cancels only its own wait; the shared request stops when every caller has cancelled.
 */
export const sharedGet = (
  key: string,
  signal: AbortSignal | undefined,
  load: (signal: AbortSignal) => Promise<string>,
  now: () => number = Date.now,
): Promise<string> => {
  if (signal?.aborted) return Promise.reject(abortError());

  const cached = recent.get(key);
  if (cached && now() - cached.at < GET_CACHE_TTL_MS) return Promise.resolve(cached.text);

  let entry = inFlight.get(key);
  if (!entry) {
    const startedIn = generation;
    const controller = new AbortController();
    const promise = load(controller.signal).then((text) => {
      if (startedIn === generation) {
        recent.delete(key);
        recent.set(key, { text, at: now() });
        if (recent.size > MAX_CACHED) recent.delete(recent.keys().next().value!);
      }
      return text;
    });
    const created: InFlight = { promise, controller, waiters: 0 };
    const forget = () => {
      if (inFlight.get(key) === created) inFlight.delete(key);
    };
    promise.then(forget, forget);
    inFlight.set(key, created);
    entry = created;
  }

  const shared = entry;
  shared.waiters++;
  if (!signal) return shared.promise;

  return new Promise<string>((resolve, reject) => {
    const leave = () => {
      shared.waiters--;
      if (shared.waiters === 0) {
        if (inFlight.get(key) === shared) inFlight.delete(key);
        shared.controller.abort();
      }
      reject(abortError());
    };
    signal.addEventListener('abort', leave, { once: true });
    shared.promise.then(
      (text) => {
        signal.removeEventListener('abort', leave);
        resolve(text);
      },
      (error: unknown) => {
        signal.removeEventListener('abort', leave);
        reject(error);
      },
    );
  });
};
