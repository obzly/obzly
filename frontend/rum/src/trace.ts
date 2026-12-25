import { randomBytes, toHex } from './session';

// The server recognises the browser's span id by this ("obzlyrum"):
// rum_core.IsBrowserParent.
const PARENT_MASK = [0x6f, 0x62, 0x7a, 0x6c, 0x79, 0x72, 0x75, 0x6d];

export interface Trace {
  id: string;
  header: string;
}

export const newTrace = (random: (length: number) => Uint8Array = randomBytes): Trace => {
  let trace: Uint8Array;
  let parent: Uint8Array;
  // An all-zero span id isn't valid.
  do {
    trace = random(16);
    parent = Uint8Array.from(PARENT_MASK, (mask, i) => trace[i] ^ mask);
  } while (!parent.some(Boolean));
  const id = toHex(trace);
  return { id, header: `00-${id}-${toHex(parent)}-01` };
};

/** The trace id of a traceparent the page set itself. */
export const traceIdOf = (traceparent: string): string | undefined =>
  /^\s*[\da-f]{2}-([\da-f]{32})-/i.exec(traceparent)?.[1].toLowerCase();

/** Listed origins may start with "*." for every subdomain, as allowed sites can. */
export const isTraceTarget = (origin: string, pageOrigin: string, listed: string[]): boolean =>
  origin === pageOrigin ||
  listed.some((entry) => {
    const [scheme, host] = entry.split('://*.');
    return host
      ? origin.startsWith(`${scheme}://`) && origin.endsWith(`.${host}`)
      : entry === origin;
  });
