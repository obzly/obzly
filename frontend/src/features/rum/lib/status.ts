import dayjs from 'dayjs';
import relativeTime from 'dayjs/plugin/relativeTime';

import type { RumApp } from '../../../entity/rum';
import type { ChangeTone } from '../../../shared/ui/v2';

dayjs.extend(relativeTime);

const RECEIVING_MS = 15 * 60_000;

/** The daily limit also ends the day at this much stored data per event (rum_core.DailyBytesPerEvent). */
const BYTES_PER_EVENT = 2048;

export const isLimitReached = (
  app: Pick<RumApp, 'rateLimitsEnabled' | 'eventsToday' | 'bytesToday' | 'dailyLimit'>,
): boolean =>
  app.rateLimitsEnabled &&
  (app.eventsToday >= app.dailyLimit || app.bytesToday >= app.dailyLimit * BYTES_PER_EVENT);

export const appStatus = (app: RumApp, now: number): { label: string; tone: ChangeTone } => {
  if (!app.enabled) return { label: 'Turned off', tone: 'neutral' };
  if (isLimitReached(app)) return { label: 'Daily limit reached', tone: 'bad' };
  if (app.lastEventAt && now - Date.parse(app.lastEventAt) <= RECEIVING_MS) {
    return { label: 'Receiving', tone: 'good' };
  }
  return { label: 'No recent data', tone: 'neutral' };
};

/** The last event's time is only kept for a while, so null doesn't mean never. */
export const ago = (iso: string | null): string => (iso ? dayjs(iso).fromNow() : 'None lately');
