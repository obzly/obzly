import { traceIdOf } from './trace';
import type { Trace } from './trace';

export interface RequestDetails {
  m: string;
  url: string;
  /** 0 = network failure; absent when the browser hides it (no-cors). */
  st?: number;
  dur: number;
  tid?: string;
}

interface Started {
  /** The trace to add to this request, if any. */
  trace?: Trace;
  finish: (details: Omit<RequestDetails, 'url'>) => void;
}

export interface NetworkHooks {
  /** Undefined: leave the request alone. */
  start: (url: string) => Started | undefined;
  /** A failure the page may leave unhandled is the page's, though it passed through here. */
  passed: (error: unknown) => void;
}

interface Call {
  /** The arguments to use instead, when a header was added. */
  args?: [RequestInfo | URL, RequestInit];
  finish: (status?: number) => void;
}

interface Opened {
  method: string;
  url: string;
  /** The traceparent the page set. */
  own?: string;
  finish?: (status?: number) => void;
}

const HEADER = 'traceparent';

const isPlainObject = (value: object): boolean => {
  const proto: unknown = Object.getPrototypeOf(value);
  return proto === null || proto === Object.prototype;
};

// Reading any other kind of headers (a generator, say) could use them up.
const canRead = (init: RequestInit | undefined): boolean =>
  !init ||
  (isPlainObject(init) &&
    (!init.headers ||
      init.headers instanceof Headers ||
      Array.isArray(init.headers) ||
      isPlainObject(init.headers)));

const timer = (
  started: Started,
  method: string,
  traceId: () => string | undefined,
): ((status?: number) => void) => {
  const begin = performance.now();
  return (st) =>
    started.finish({
      m: method.toUpperCase().slice(0, 10),
      st,
      dur: Math.round(performance.now() - begin),
      tid: traceId(),
    });
};

const beginFetch = (
  hooks: NetworkHooks,
  input: RequestInfo | URL,
  init?: RequestInit,
): Call | undefined => {
  const request = input instanceof Request ? input : undefined;
  if (!request && typeof input !== 'string' && !(input instanceof URL)) return;
  const started = hooks.start(request ? request.url : String(input));
  if (!started) return;

  let args: Call['args'];
  let tid: string | undefined;
  if (canRead(init)) {
    const headers = new Headers(init?.headers ?? request?.headers);
    const own = headers.get(HEADER);
    if (own !== null) {
      tid = traceIdOf(own);
    } else if (started.trace && (init?.mode ?? request?.mode) !== 'no-cors') {
      headers.set(HEADER, started.trace.header);
      tid = started.trace.id;
      args = [input, { ...init, headers }];
      // Any option resets a Request's referrer, so its own goes along.
      if (request && !(init && Object.keys(init).length)) {
        args[1].referrer = request.referrer;
        args[1].referrerPolicy = request.referrerPolicy;
      }
    }
  }
  const method = init?.method ?? request?.method ?? 'GET';
  return { args, finish: timer(started, String(method), () => tid) };
};

/** Cancelled by the page, which is no failure. A timeout is one. */
const isCancelled = (error: unknown, [input, init]: Parameters<typeof fetch>): boolean => {
  const name = (error as Error | undefined)?.name;
  const signal = init?.signal ?? (input instanceof Request ? input.signal : undefined);
  return name !== 'TimeoutError' && (name === 'AbortError' || signal?.aborted === true);
};

const quietly = (run: () => void) => {
  try {
    run();
  } catch {
    // Never the page's problem.
  }
};

// In tail position on purpose: see hasTailCalls.
const stackLines = (calls: number): number =>
  calls ? stackLines(calls - 1) : String(new Error().stack).split('\n').length;

// Not in tail position, so these calls stay on the stack in every browser.
const keptLines = (calls: number): number =>
  calls ? keptLines(calls - 1) + 0 : String(new Error().stack).split('\n').length;

const findTailCalls = (): boolean => {
  try {
    // A page can cut its stacks so short that calls are missing anyway.
    return stackLines(3) === stackLines(0) && keptLines(3) > keptLines(0);
  } catch {
    // The page may prepare stacks itself.
    return false;
  }
};

/**
 * Safari hides an error from the page when the call that failed came from another
 * site's file, even with crossorigin. But it alone drops a strict function from the
 * stack when that returns another call's result, as if the page had called directly.
 */
export const hasTailCalls = findTailCalls();

/** Passes a page's call on; its failure stays the page's. Return it as it is: a tail call. */
export const passOn = <A extends unknown[], T>(
  { passed }: Pick<NetworkHooks, 'passed'>,
  original: (...args: A) => T,
  self: unknown,
  args: A,
): T => {
  if (hasTailCalls) return original.apply(self, args);
  try {
    return original.apply(self, args);
  } catch (error) {
    passed(error);
    throw error;
  }
};

const patchFetch = (hooks: NetworkHooks) => {
  const original = window.fetch;
  window.fetch = function (this: unknown, ...args: Parameters<typeof fetch>) {
    let call: Call | undefined;
    quietly(() => {
      call = beginFetch(hooks, ...args);
    });
    const promise = passOn(hooks, original, this, call?.args ?? args);
    if (typeof promise?.then !== 'function') return promise;
    // The derived promise goes back, so a failure nobody handles still counts as unhandled.
    return promise.then(
      (response) => {
        quietly(() =>
          call?.finish(response.type.startsWith('opaque') ? undefined : response.status),
        );
        return response;
      },
      (error: unknown) => {
        quietly(() => {
          if (!isCancelled(error, args)) call?.finish(0);
        });
        hooks.passed(error);
        throw error;
      },
    );
  };
};

const patchXhr = (hooks: NetworkHooks) => {
  const proto = XMLHttpRequest.prototype;
  const { open, send, setRequestHeader } = proto;
  const opened = new WeakMap<XMLHttpRequest, Opened>();
  const watched = new WeakSet<XMLHttpRequest>();

  const settle = (xhr: XMLHttpRequest) =>
    quietly(() => {
      const request = opened.get(xhr);
      // Not over: the page's own listener ran first and used the object again.
      if (!request?.finish || xhr.readyState !== 4) return;
      const { finish } = request;
      request.finish = undefined;
      finish(xhr.status);
    });

  proto.open = function (this: XMLHttpRequest, ...args: unknown[]) {
    quietly(() => {
      // Used again from a listener that ran before this script's. Without a
      // status it may have been cancelled, so it isn't counted.
      if (this.status) settle(this);
      opened.set(this, { method: String(args[0]), url: String(args[1]) });
    });
    return passOn(hooks, open as (...args: unknown[]) => void, this, args);
  } as typeof open;

  proto.setRequestHeader = function (this: XMLHttpRequest, ...args: [string, string]) {
    quietly(() => {
      const request = opened.get(this);
      if (request && String(args[0]).toLowerCase() === HEADER) request.own = String(args[1]);
    });
    return passOn(hooks, setRequestHeader, this, args);
  };

  proto.send = function (this: XMLHttpRequest, ...args: [(XMLHttpRequestBodyInit | Document)?]) {
    quietly(() => {
      const request = opened.get(this);
      const started = request && hooks.start(request.url);
      if (!started) return;
      let tid = request.own === undefined ? undefined : traceIdOf(request.own);
      if (request.own === undefined && started.trace) {
        setRequestHeader.call(this, HEADER, started.trace.header);
        tid = started.trace.id;
      }
      request.finish = timer(started, request.method, () => tid);
      // Once per object: some pages send thousands of requests with one.
      if (watched.has(this)) return;
      watched.add(this);
      for (const type of ['load', 'error', 'timeout']) {
        this.addEventListener(type, () => settle(this));
      }
    });
    return passOn(hooks, send, this, args);
  };
};

/** Once per page and never undone: another script may have wrapped these since. */
export const watchNetwork = (hooks: NetworkHooks) => {
  // Each on its own: a page may have locked one of them, which throws here.
  if (typeof window.fetch === 'function') quietly(() => patchFetch(hooks));
  if (typeof window.XMLHttpRequest === 'function') quietly(() => patchXhr(hooks));
};
