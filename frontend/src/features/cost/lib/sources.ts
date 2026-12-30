import dayjs from 'dayjs';

import type { SourceStatus } from '../../../entity/cost';

/** Connections refresh at least once a day, so one that delivered since can't be gone. */
const QUIET_DAYS = 3;

/**
 * Whether nothing reads this source any more, so its data may be removed: its Site knows that, or
 * (gone before v1.3.11) the connection isn't among the known ones and stopped delivering.
 */
export const isSourceGone = (
  source: SourceStatus,
  knownConnections: string[] | undefined,
  now: Date,
): boolean =>
  !!source.retired ||
  (knownConnections !== undefined &&
    !knownConnections.includes(source.connectionId) &&
    dayjs(now).diff(source.deliveredAt, 'day') >= QUIET_DAYS);

/** Up to three missing ranges as text: '2026-12-10, 2026-12-14 to 2026-12-16'. */
export const missingDays = (missing: [string, string][]): string => {
  const shown = missing.slice(-3).map(([from, to]) => (from === to ? from : `${from} to ${to}`));
  return missing.length > 3 ? `${shown.join(', ')} and earlier days` : shown.join(', ');
};
