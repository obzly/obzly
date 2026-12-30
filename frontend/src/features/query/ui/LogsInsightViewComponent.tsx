import React from 'react';

import type { RuleRequest } from '../../../entity/alerting';
import type { QueryNode } from '../../../entity/query';
import { PageSpinner } from '../../../shared/ui/LazyBoundary';
import { lazyComponent } from '../../../shared/ui/lazyComponent';
import { LogHealthMapTabComponent } from './LogHealthMapTabComponent';
import { LogPatternsTabComponent } from './LogPatternsTabComponent';
import { LogVolumeTabComponent } from './LogVolumeTabComponent';
import type { TimeRange } from './TimeRangePickerComponent';

// Only the Web analytics view uses it; keep it off the Logs page load.
const WebAnalyticsComponent = lazyComponent(
  () => import('../../webAnalytics/ui/WebAnalyticsComponent'),
  'WebAnalyticsComponent',
  { fallback: <PageSpinner height={320} /> },
);

interface Props {
  /** A LOGS_VIEWS key other than Search. */
  view: string;
  projectId: string;
  /** The search on screen (null: every log). */
  query: QueryNode | null;
  searchText: string;
  /** Set when the search also comes from the Advanced builder or hides levels. */
  otherFilters?: string[];
  onClearFilters: () => void;
  /** Whether the user may change the project's sampling and alert rules. */
  canManage: boolean;
  onCreateAlert?: (draft: Partial<RuleRequest>) => void;
  /** Back to Search showing (exclude: hiding) a pattern over range. */
  onPatternFilter: (hash: string, exclude: boolean, range: TimeRange) => void;
  /** Back to Search on these clauses over range; the health map adds them to its search. */
  onOpenLogs: (clauses: string[], range: TimeRange) => void;
  /** Back to Search over range with "field = value" (exclude: "≠") added. */
  onFilter: (field: string, value: string, exclude: boolean, range: TimeRange) => void;
  onOpenInfrastructure?: () => void;
}

/** The Logs page's views besides Search (see LOGS_VIEWS). */
export const LogsInsightViewComponent = ({
  view,
  projectId,
  query,
  searchText,
  otherFilters,
  onClearFilters,
  canManage,
  onCreateAlert,
  onPatternFilter,
  onOpenLogs,
  onFilter,
  onOpenInfrastructure,
}: Props): React.JSX.Element | null => {
  switch (view) {
    case 'patterns':
      return (
        <LogPatternsTabComponent
          projectId={projectId}
          query={query}
          searchText={searchText}
          otherFilters={otherFilters}
          onClearFilters={onClearFilters}
          canManage={canManage}
          onCreateAlert={onCreateAlert}
          onPatternFilter={onPatternFilter}
        />
      );
    case 'volume':
      return (
        <LogVolumeTabComponent
          projectId={projectId}
          canManage={canManage}
          onOpenLogs={onOpenLogs}
        />
      );
    case 'health':
      return (
        <LogHealthMapTabComponent
          projectId={projectId}
          query={query}
          searchText={searchText}
          otherFilters={otherFilters}
          onClearFilters={onClearFilters}
          onOpenLogs={onOpenLogs}
          onFilter={onFilter}
          onOpenInfrastructure={onOpenInfrastructure}
        />
      );
    case 'web':
      return <WebAnalyticsComponent projectId={projectId} onOpenLogs={onOpenLogs} />;
    default:
      return null;
  }
};
