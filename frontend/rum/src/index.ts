// Obzly's browser script. It runs on other people's pages: nothing here may
// throw into them, print, or change what their own code sees.
import { describeError, isFrom, readError } from './errors';
import type { ErrorDetails } from './errors';
import { maskPath, maskUrl } from './mask';
import { hasTailCalls, passOn, watchNetwork } from './network';
import type { NetworkHooks } from './network';
import { createSender } from './sender';
import type { RumEvent } from './sender';
import { createSession, forgetSession, isSampled, randomBytes, toHex } from './session';
import type { Session } from './session';
import { readSettings } from './settings';
import type { Settings } from './settings';
import { isTraceTarget, newTrace } from './trace';
import { watchVitals } from './vitals';
import type { VitalsWatch } from './vitals';

interface Config {
  sample: number;
  trace: boolean;
  traceTo: string[];
  consent: boolean;
  remember: boolean;
}

interface View {
  id: string;
  sid: string;
  /** As in the address bar, to notice changes; only `path` is sent. */
  rawPath: string;
  path: string;
  at: number;
  errors: Set<string>;
}

declare global {
  interface Window {
    obzlyRum?: { start: () => void; stop: () => void };
  }
}

const MAX_ERRORS_PER_VIEW = 20;
const MAX_SEEN_PER_VIEW = 200;

const guard =
  <A extends unknown[]>(run: (...args: A) => void) =>
  (...args: A): void => {
    try {
      run(...args);
    } catch {
      // Never the page's problem.
    }
  };

const boot = () => {
  let settings: Settings | undefined;
  // A malformed address in the tag: obzlyRum below must exist all the same.
  guard(() => {
    settings = readSettings(document, location.origin);
  })();
  // Bound now: requests of this script never go through its own watching.
  const send = window.fetch?.bind(window);
  let config: Config | undefined;
  let session: Session | undefined;
  let vitals: VitalsWatch | undefined;
  let view: View | undefined;
  // The loaded view, until its event is queued: it waits for the load time.
  let loading: View | undefined;
  let loaded: View | undefined;
  let bootedAt = Date.now();
  let running = false;
  let gone = false;
  // Counts starts and cache restores: a request from before one isn't reported after it.
  let period = 0;
  // A sandboxed frame has no origin of its own: the server would refuse its
  // data, and a trace header would make its requests to its own site preflight.
  let over = window.origin === 'null' || !settings || !send || !/^https?:$/.test(location.protocol);
  let consented = false;
  let stopped = false;
  // Errors from before the config arrived; nothing else is collected then.
  let early: { at: number; details: ErrorDetails }[] | undefined = [];
  // As thrown, to notice a repeated error before spending time on it.
  const seen = new Set<string>();
  // Thrown out of a function this script wraps: the page's all the same.
  const passedErrors = new WeakSet<object>();
  // In the back/forward cache, the visitor may withdraw on another page.
  let frozen = false;

  const end = () => {
    running = false;
    over = true;
    early = undefined;
  };

  const sender = createSender({
    url: settings ? `${settings.endpoint}?key=${encodeURIComponent(settings.key)}` : '',
    release: settings?.release,
    fetch: send,
    onStop: end,
  });

  const emit = (t: RumEvent['t'], from: View, at: number, fields?: object) =>
    sender.push(from.sid, { t, at, vid: from.id, path: from.path, ...fields });

  /** Ends collecting until the next start(), and drops what wasn't sent. */
  const suspend = () => {
    consented = running = false;
    loading = early = undefined;
    seen.clear();
    vitals?.take();
    sender.clear();
  };

  const freeze = () => {
    suspend();
    frozen = true;
  };

  // Not left to pageshow alone: the page's own listener may call start() first.
  const thaw = () => {
    if (!frozen) return;
    frozen = false;
    // Firefox still shows a restored page what was stored when it was left.
    forgetSession();
  };

  const beginView = (at: number) => {
    seen.clear();
    view = {
      id: toHex(randomBytes(8)),
      sid: (session as Session).id(),
      rawPath: location.pathname,
      path: maskPath(location.pathname),
      at,
      errors: new Set(),
    };
    return view;
  };

  const beginRoute = () => emit('view', beginView(Date.now()), Date.now(), { nav: 'route' });

  const sendLoading = () => {
    if (!loading) return;
    const entry = performance.getEntriesByType('navigation')[0] as
      (PerformanceNavigationTiming & { activationStart?: number }) | undefined;
    const load = entry?.loadEventEnd
      ? Math.max(0, Math.round(entry.loadEventEnd - (entry.activationStart ?? 0)))
      : undefined;
    emit('view', loading, loading.at, { nav: 'load', load });
    loading = undefined;
  };

  // Keeps the session going. After 30 idle minutes or 4 hours a new one
  // begins, with its own view. False when that one isn't kept.
  const active = (): boolean => {
    if (!running || !session || !config) return false;
    if (!session.touch()) return true;
    sendLoading();
    if (!isSampled(session.id(), config.sample)) {
      sender.flush();
      running = false;
      return false;
    }
    beginRoute();
    return true;
  };

  const reportError = (at: number, details: ErrorDetails) => {
    if (!active() || !view) return;
    const { errors } = view;
    const key = `${details.name}\n${details.msg}\n${details.stack?.split('\n', 2).join('\n')}`;
    if (errors.has(key) || errors.size >= MAX_ERRORS_PER_VIEW) return;
    errors.add(key);
    emit('error', view, at, details);
  };

  const onFailure = (kind: ErrorDetails['kind'], value: unknown, text: string) => {
    if (!running && !early) return;
    onRoute();
    // In a storm of errors the rest costs nothing.
    if (running && view && view.errors.size >= MAX_ERRORS_PER_VIEW) return;
    const error = readError(value, text);
    const key = [error.name, error.msg, error.stack].map((part) => part.slice(0, 500)).join('\n');
    if (seen.has(key) || seen.size >= MAX_SEEN_PER_VIEW) return;
    seen.add(key);
    const script = settings?.script ?? '';
    const isPassed = value !== null && typeof value === 'object' && passedErrors.has(value);
    // web-vitals failed in a browser it doesn't know: not the page's error.
    if (!isPassed && isFrom(error, script)) return;
    const details = describeError(kind, error, script);
    if (running) reportError(Date.now(), details);
    else if (early && early.length < MAX_ERRORS_PER_VIEW) early.push({ at: Date.now(), details });
  };

  // Also called before a request or an error is recorded: a change may not have been noticed yet.
  const onRoute = guard(() => {
    if (!running || !view || view.rawPath === location.pathname) return;
    sendLoading();
    vitals?.freeze();
    const before: View = view;
    // A new session has already begun this view.
    if (active() && view === before) beginRoute();
  });

  const hooks: NetworkHooks = {
    passed: (error) => {
      if (error !== null && typeof error === 'object') passedErrors.add(error);
    },
    start: (raw) => {
      if (!running || !config) return;
      onRoute();
      const url = new URL(raw, document.baseURI);
      if (!/^https?:$/.test(url.protocol) || url.href.startsWith(settings?.endpoint ?? '')) return;
      if (!active() || !view) return;
      const from = view;
      const at = Date.now();
      const startedIn = period;
      const isTraced = config.trace && isTraceTarget(url.origin, location.origin, config.traceTo);
      return {
        trace: isTraced ? newTrace() : undefined,
        finish: (details) => {
          // Leaving the page cancels its requests: not failures.
          if (!running || period !== startedIn || (gone && details.st === 0)) return;
          emit('request', from, at, { ...details, url: maskUrl(url, location.origin) });
        },
      };
    },
  };

  const watchHistory = () => {
    addEventListener('popstate', onRoute);
    // Tells about every change, without this script in between. An older browser
    // has the page's <nav id="navigation"> in its place.
    const { Navigation, navigation } = window as {
      Navigation?: new () => EventTarget;
      navigation?: unknown;
    };
    // The page may have its own Navigation class.
    if (
      typeof Navigation === 'function' &&
      navigation instanceof Navigation &&
      navigation instanceof EventTarget
    ) {
      navigation.addEventListener('currententrychange', onRoute);
      return;
    }
    if (!settings?.mayWrap) return;
    for (const name of ['pushState', 'replaceState'] as const) {
      const original = history[name];
      history[name] = function (this: History, ...args: Parameters<typeof original>) {
        if (hasTailCalls) {
          void Promise.resolve().then(onRoute);
          return passOn(hooks, original, this, args);
        }
        const result = passOn(hooks, original, this, args);
        onRoute();
        return result;
      };
    }
  };

  // There may be no later: everything goes now, the vitals the first time only.
  const sendRest = () => {
    const measured = vitals?.take();
    if (measured && loaded) emit('vitals', loaded, Date.now(), measured);
    sender.flush(true);
  };

  const watchPage = () => {
    // On the document, so web-vitals' own listeners on the window ran before.
    document.addEventListener(
      'visibilitychange',
      guard(() => {
        if (!running || document.visibilityState !== 'hidden') return;
        sendLoading();
        sendRest();
      }),
    );
    addEventListener(
      'pagehide',
      guard((event: PageTransitionEvent) => {
        gone = true;
        if (running && view) {
          sendLoading();
          emit('leave', view, Date.now());
          // Not every browser follows up with a visibilitychange.
          sendRest();
        }
        if (event.persisted && config?.consent) freeze();
      }),
    );
    addEventListener(
      'pageshow',
      guard((event: PageTransitionEvent) => {
        gone = false;
        if (!event.persisted || !running || !session || !config) return;
        // An answer that was due while the page was frozen may never come.
        sender.clear();
        period++;
        session.touch();
        running = isSampled(session.id(), config.sample);
        if (!running) return;
        vitals?.restart();
        loaded = beginView(Date.now());
        emit('view', loaded, loaded.at, { nav: 'load' });
      }),
    );
  };

  const run = () => {
    if (over || running || !config || (config.consent ? !consented : stopped)) return;
    session = createSession(config.remember);
    if (!isSampled(session.id(), config.sample)) {
      early = undefined;
      return;
    }
    running = true;
    period++;
    if (loaded) {
      // Started again after stop(): the page's load was measured already.
      beginRoute();
      return;
    }
    loaded = loading = beginView(bootedAt);
    const buffered = early;
    early = undefined;
    vitals = watchVitals();
    if (settings?.mayWrap) watchNetwork(hooks);
    // The page may have locked its history: the rest still works.
    guard(watchHistory)();
    watchPage();
    // The load time is known once the event is over.
    const afterLoad = () => setTimeout(guard(sendLoading));
    if (document.readyState === 'complete') afterLoad();
    else addEventListener('load', afterLoad, { once: true });
    buffered?.forEach(({ at, details }) => reportError(at, details));
  };

  window.obzlyRum = {
    start: guard(() => {
      thaw();
      consented = true;
      stopped = false;
      if (!config && !over) early ??= [];
      if (config?.consent) bootedAt = Date.now();
      run();
    }),
    stop: guard(() => {
      stopped = true;
      suspend();
      // Another page of this tab may have stored it.
      forgetSession();
    }),
  };
  if (over || !settings) return;

  addEventListener(
    'error',
    guard((event: ErrorEvent) => onFailure('error', event.error, event.message)),
  );
  addEventListener(
    'unhandledrejection',
    guard((event: PromiseRejectionEvent) => onFailure('rejection', event.reason, '')),
  );

  // Left before the config arrived, when watchPage doesn't run yet.
  addEventListener(
    'pagehide',
    guard((event: PageTransitionEvent) => {
      if (event.persisted && !config) freeze();
    }),
  );
  addEventListener('pageshow', guard(thaw));

  const { endpoint, key } = settings;
  const configure = () => {
    send(`${endpoint}/config?key=${encodeURIComponent(key)}`, {
      credentials: 'omit',
      referrerPolicy: 'strict-origin',
      priority: 'low',
    })
      .then((response) => (response.ok ? (response.json() as Promise<Config>) : undefined))
      .then((answer) => {
        if (!answer || !(answer.sample > 0)) return end();
        config = {
          sample: answer.sample,
          trace: answer.trace === true,
          traceTo: Array.isArray(answer.traceTo) ? answer.traceTo : [],
          consent: answer.consent !== false,
          remember: answer.remember === true,
        };
        // Before consent nothing is kept, not even in memory.
        if (config.consent && !consented) early = undefined;
        run();
      })
      .catch(guard(end));
  };
  // A page prepared in the background may never be shown.
  if ((document as { prerendering?: boolean }).prerendering) {
    document.addEventListener(
      'prerenderingchange',
      guard(() => {
        bootedAt = Date.now();
        configure();
      }),
      { once: true },
    );
  } else {
    configure();
  }
};

guard(() => {
  // The page may include the script twice.
  if (typeof window.obzlyRum?.start === 'function') return;
  boot();
})();
