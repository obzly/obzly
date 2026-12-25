import type { RumRange } from '../../../entity/rum';
import { RANGES } from './ranges';

export type SectionKey = 'overview' | 'pages' | 'errors' | 'sessions' | 'web-apps';

export const SECTION_TABS: { key: SectionKey; label: string }[] = [
  { key: 'overview', label: 'Overview' },
  { key: 'pages', label: 'Pages' },
  { key: 'errors', label: 'Errors' },
  { key: 'sessions', label: 'Sessions' },
  { key: 'web-apps', label: 'Web apps' },
];

const SECTION_KEY = 'rum_section';
const RANGE_KEY = 'rum_range';
const appKey = (projectId: string) => `rum_app:${projectId}`;

const read = (key: string): string | null => {
  try {
    return localStorage.getItem(key);
  } catch {
    return null;
  }
};

const write = (key: string, value: string): void => {
  try {
    localStorage.setItem(key, value);
  } catch {
    // Storage unavailable (private mode); the choice just isn't remembered.
  }
};

const isSection = (value: string | null | undefined): value is SectionKey =>
  SECTION_TABS.some((tab) => tab.key === value);

/** The section a link names, else the last one used. */
export const initialSection = (linked?: string): SectionKey => {
  if (isSection(linked)) return linked;
  const stored = read(SECTION_KEY);
  return isSection(stored) ? stored : 'overview';
};

export const rememberSection = (section: SectionKey): void => write(SECTION_KEY, section);

export const initialRange = (): RumRange =>
  RANGES.find((range) => range.value === read(RANGE_KEY))?.value ?? '24h';

export const rememberRange = (range: RumRange): void => write(RANGE_KEY, range);

export const rememberedApp = (projectId: string): string | undefined =>
  read(appKey(projectId)) ?? undefined;

export const rememberApp = (projectId: string, appId: string): void =>
  write(appKey(projectId), appId);
