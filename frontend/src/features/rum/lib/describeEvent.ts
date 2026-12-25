import type { RumSessionEvent } from '../../../entity/rum';
import { rateVital } from '../../../shared/lib/webVitals';
import { formatMs } from './format';

export type EventTone = 'good' | 'warn' | 'bad' | 'neutral';

export interface DescribedEvent {
  text: string;
  note: string;
  tone: EventTone;
}

/** A 4xx, 5xx or network failure; an unknown status is not one. */
export const isFailedRequest = (status: number | null): boolean =>
  status !== null && (status === 0 || status >= 400);

const loadTone = (lcp: number): EventTone => {
  const rating = rateVital('lcp', lcp);
  if (rating === 'good') return 'good';
  return rating === 'poor' ? 'bad' : 'warn';
};

const describeLoad = (lcp: number | null) => ({
  note: lcp === null ? '' : `LCP ${formatMs(lcp)}, ${rateVital('lcp', lcp)}`,
  tone: lcp === null ? ('neutral' as const) : loadTone(lcp),
});

const describeRequest = (event: RumSessionEvent): DescribedEvent => {
  const failed = isFailedRequest(event.status);
  const outcome = event.status === 0 ? 'failed' : (event.status?.toString() ?? '');
  const time = event.durationMs === null ? '' : formatMs(event.durationMs);
  return {
    text: `${event.method ?? ''} ${event.url ?? ''}`.trim(),
    note: outcome && time ? `${outcome} after ${time}` : outcome || time,
    tone: failed ? 'bad' : 'neutral',
  };
};

/** One line of a session's timeline, as plain text: all of it can come from the visitor. */
export const describeEvent = (event: RumSessionEvent): DescribedEvent => {
  switch (event.type) {
    case 'view':
      return { text: `Opened ${event.page}`, ...describeLoad(event.lcp) };
    case 'vitals':
      return { text: `Page speed of ${event.page}`, ...describeLoad(event.lcp) };
    case 'error': {
      const parts = [event.name, event.message].filter(Boolean);
      return { text: parts.join(': ') || 'Error', note: 'error', tone: 'bad' };
    }
    case 'request':
      return describeRequest(event);
    case 'leave':
      return { text: `Left ${event.page}`, note: '', tone: 'neutral' };
    default:
      return { text: event.type, note: '', tone: 'neutral' };
  }
};

/** "TypeError: can't read 'total'", without repeating a name the message already starts with. */
export const errorTitle = (error: { name: string; message: string }): string => {
  if (!error.message) return error.name || 'Error';
  if (!error.name || error.message.startsWith(error.name)) return error.message;
  return `${error.name}: ${error.message}`;
};
