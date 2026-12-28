// Pure helpers behind the Incidents list and detail.
import type { Session } from '../../../entity/correlation';
// The file, not the index: the index loads the API module, which needs a browser.
import {
  type IncidentSubject,
  mainSubject,
  otherServices,
} from '../../../entity/correlation/model/incident';

/** A detail holds at most the first 100 signals and the latest 200. */
const FIRST_SIGNALS = 100;
const LATEST_SIGNALS = 200;

/** Every service or monitor in the sessions with how many it appears in, most first. */
export const countSubjects = (sessions: Session[]): (IncidentSubject & { count: number })[] => {
  const subjects = new Map<string, IncidentSubject & { count: number }>();
  for (const session of sessions) {
    const others = otherServices(session).map((name) => ({ key: `service:${name}`, name }));
    for (const subject of [mainSubject(session), ...others]) {
      const known = subjects.get(subject.key);
      if (known) known.count += 1;
      else subjects.set(subject.key, { ...subject, count: 1 });
    }
  }
  return [...subjects.values()].sort((a, b) => b.count - a.count);
};

/**
 * Sessions open in each slice of [from, to]. By window and not by creation time: an incident can
 * last for days, and one opened before the range would otherwise look like a spike in its first
 * slice.
 */
export const openPerBucket = (
  sessions: Session[],
  from: number,
  to: number,
  buckets: number,
): number[] => {
  const width = Math.max(to - from, 1) / buckets;
  const slot = (at: string) => Math.floor((Date.parse(at) - from) / width);
  const counts = new Array<number>(buckets).fill(0);
  for (const session of sessions) {
    const last = Math.min(slot(session.windowEnd), buckets - 1);
    for (let index = Math.max(slot(session.windowStart), 0); index <= last; index++) {
      counts[index] += 1;
    }
  }
  return counts;
};

export interface SignalGap {
  /** Signals the response left out. */
  hidden: number;
  text: string;
  /** The first signal after the gap; undefined when its place isn't known. */
  index?: number;
}

/** What a detail left out of a long incident, or undefined when it holds every signal. */
export const signalGap = (shown: number, signalCount?: number): SignalGap | undefined => {
  if (!signalCount || signalCount <= shown) return undefined;
  const total = signalCount.toLocaleString();
  if (shown !== FIRST_SIGNALS + LATEST_SIGNALS) {
    return { hidden: signalCount - shown, text: `Showing ${shown} of ${total} signals` };
  }
  return {
    hidden: signalCount - shown,
    text: `Showing the first ${FIRST_SIGNALS} and the latest ${LATEST_SIGNALS} of ${total} signals`,
    index: FIRST_SIGNALS,
  };
};

/** Whether the impact covers only the end of the incident (the API counts at most 24 h). */
export const isImpactPartial = (sessionStart: string, countedStart: string): boolean =>
  Date.parse(countedStart) - Date.parse(sessionStart) > 60_000;
