const STORAGE_KEY = 'obzly_rum';
const IDLE_MS = 30 * 60_000;
const MAX_MS = 4 * 3_600_000;
// Writing to sessionStorage blocks the page, so `last` is saved this often at most.
const SAVE_EVERY_MS = 30_000;

interface Stored {
  id: string;
  start: number;
  last: number;
}

export interface Session {
  id: () => string;
  /** Marks activity. True when the old session had ended and a new one began. */
  touch: () => boolean;
}

export const randomBytes = (length: number): Uint8Array =>
  crypto.getRandomValues(new Uint8Array(length));

export const toHex = (bytes: Uint8Array): string =>
  Array.from(bytes, (byte) => (byte < 16 ? '0' : '') + byte.toString(16)).join('');

/** The server drops sessions by the same hash: rum_core.Sampled. */
export const isSampled = (sid: string, percent: number): boolean => {
  let hash = 0x811c9dc5;
  for (let i = 0; i < sid.length; i++) hash = Math.imul(hash ^ sid.charCodeAt(i), 16777619);
  return (hash >>> 0) % 10_000 < percent * 100;
};

/** Also what another page of this tab stored. */
export const forgetSession = () => {
  try {
    sessionStorage.removeItem(STORAGE_KEY);
  } catch {
    // Blocked: nothing was stored.
  }
};

export const createSession = (remember: boolean): Session => {
  let current: Stored | undefined;
  let savedAt = 0;

  // sessionStorage throws when the browser blocks it: then it's memory only.
  const read = () => {
    if (!remember) return;
    try {
      const stored = JSON.parse(sessionStorage.getItem(STORAGE_KEY) ?? 'null') as Stored | null;
      if (stored && /^[\da-f]{32}$/.test(stored.id) && stored.start > 0 && stored.last > 0) {
        current = { id: stored.id, start: stored.start, last: stored.last };
      }
    } catch {
      // Unreadable: a new session.
    }
  };
  const save = (now: number) => {
    savedAt = now;
    if (!remember) return;
    try {
      sessionStorage.setItem(STORAGE_KEY, JSON.stringify(current));
    } catch {
      // Blocked or full.
    }
  };

  const touch = (): boolean => {
    const now = Date.now();
    if (current && now - current.last <= IDLE_MS && now - current.start <= MAX_MS) {
      current.last = now;
      if (now - savedAt > SAVE_EVERY_MS) save(now);
      return false;
    }
    current = { id: toHex(randomBytes(16)), start: now, last: now };
    save(now);
    return true;
  };

  read();
  touch();
  return {
    id: () => (current as Stored).id,
    touch,
  };
};
