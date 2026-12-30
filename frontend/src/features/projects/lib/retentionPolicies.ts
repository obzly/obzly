import type { RetentionPolicy } from '../../../entity/projects/model/RetentionPolicy';

// What a user can change; the rest is only read.
const settingsOf = (policy: RetentionPolicy | undefined): string =>
  JSON.stringify({ ...policy, updatedAt: undefined, sampleStats: undefined });

const bySignal = (policies: RetentionPolicy[], signal: string) =>
  policies.find((p) => p.signal === signal);

/** The policies that differ from the saved ones: only these are sent. */
export const changedPolicies = (
  saved: RetentionPolicy[],
  edited: RetentionPolicy[],
): RetentionPolicy[] =>
  edited.filter((p) => settingsOf(p) !== settingsOf(bySignal(saved, p.signal)));

/** Whether somebody changed one of the signals since `saved` was read. */
export const changedMeanwhile = (
  saved: RetentionPolicy[],
  latest: RetentionPolicy[],
  signals: string[],
): boolean =>
  signals.some(
    (signal) => settingsOf(bySignal(saved, signal)) !== settingsOf(bySignal(latest, signal)),
  );
