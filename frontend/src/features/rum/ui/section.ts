import { type RumApp, type RumFilter, type RumQuery, rumQueryString } from '../../../entity/rum';
import type { OpenTrace } from './parts';

/** What the drawer shows. */
export type Detail =
  | { kind: 'page'; page: string }
  | { kind: 'error'; group: string }
  | { kind: 'session'; id: string };

export interface SectionProps {
  projectId: string;
  app: RumApp;
  query: RumQuery;
  refreshToken: number;
  onRefresh: () => void;
  onFilter: (filter: RumFilter | undefined) => void;
  onOpen: (detail: Detail) => void;
  onOpenTrace: OpenTrace;
}

export const loadKey = (
  { projectId, query, refreshToken }: Pick<SectionProps, 'projectId' | 'query' | 'refreshToken'>,
  ...more: string[]
): string => [projectId, rumQueryString(query), refreshToken, ...more].join(' ');
