import type { RumApp, RumAppRequest } from '../../../entity/rum';
import { MAX_SITES, joinSites, parseSites } from './origins';

export const MAX_NAME_LENGTH = 64;
export const MIN_DAILY_LIMIT = 1000;
export const MAX_DAILY_LIMIT = 1_000_000_000;

/** What the form holds: the request, with both site lists as typed. */
export type AppDraft = Omit<RumAppRequest, 'allowedOrigins' | 'traceOrigins' | 'enabled'> & {
  sites: string;
  traceSites: string;
};

export const NEW_APP: AppDraft = {
  name: '',
  sites: '',
  sampleRate: 100,
  rateLimitsEnabled: true,
  dailyLimit: 2_000_000,
  // Off: the trace header makes a request fail that redirects to a site refusing it.
  traceEnabled: false,
  traceSites: '',
  waitForConsent: false,
  rememberSession: true,
  countryEnabled: true,
};

export const draftOf = (app: RumApp): AppDraft => ({
  name: app.name,
  sites: joinSites(app.allowedOrigins),
  sampleRate: app.sampleRate,
  rateLimitsEnabled: app.rateLimitsEnabled,
  dailyLimit: app.dailyLimit,
  traceEnabled: app.traceEnabled,
  traceSites: joinSites(app.traceOrigins),
  waitForConsent: app.waitForConsent,
  rememberSession: app.rememberSession,
  countryEnabled: app.countryEnabled,
});

export const requestOf = (draft: AppDraft, enabled: boolean): RumAppRequest => {
  const { sites, traceSites, ...rest } = draft;
  return {
    ...rest,
    name: draft.name.trim(),
    allowedOrigins: parseSites(sites).sites,
    traceOrigins: parseSites(traceSites).sites,
    enabled,
  };
};

export type DraftProblems = Partial<Record<keyof AppDraft, string[]>>;

const siteProblems = (text: string, allowWildcard = true): string[] => {
  const { sites, problems } = parseSites(text, allowWildcard);
  const messages = problems.map((problem) => `${problem.site}: ${problem.message}`);
  if (sites.length > MAX_SITES) messages.push(`At most ${MAX_SITES} sites`);
  return messages;
};

const isWholeBetween = (value: number, min: number, max: number): boolean =>
  Number.isInteger(value) && value >= min && value <= max;

/** What the server would refuse, by field; empty when the draft can be saved. */
export const draftProblems = (draft: AppDraft): DraftProblems => {
  const problems: DraftProblems = {};
  const name = draft.name.trim();
  if (!name) problems.name = ['Give it a name'];
  else if (name.length > MAX_NAME_LENGTH) problems.name = [`At most ${MAX_NAME_LENGTH} characters`];

  const sites = siteProblems(draft.sites);
  if (!sites.length && !parseSites(draft.sites).sites.length) {
    sites.push('Name at least one site, such as https://shop.example.com');
  }
  if (sites.length) problems.sites = sites;
  const traceSites = siteProblems(draft.traceSites, false);
  if (traceSites.length) problems.traceSites = traceSites;

  if (!isWholeBetween(draft.sampleRate, 1, 100)) {
    problems.sampleRate = ['A whole number from 1 to 100'];
  }
  if (!isWholeBetween(draft.dailyLimit, MIN_DAILY_LIMIT, MAX_DAILY_LIMIT)) {
    problems.dailyLimit = ['A whole number from 1,000 to 1,000,000,000'];
  }
  return problems;
};

export const isDirty = (draft: AppDraft, saved: AppDraft): boolean =>
  (Object.keys(saved) as (keyof AppDraft)[]).some((key) => draft[key] !== saved[key]);
