import { Alert, Button } from 'antd';
import type { JSX } from 'react';

import { type RumCount, rumApi } from '../../../entity/rum';
import { getHttpStatus } from '../../../shared/api/apiHelper';
import { Card, KpiTile, RankedList } from '../../../shared/ui/v2';
import { errorTitle } from '../lib/describeEvent';
import { dateTime, formatNumber } from '../lib/format';
import { isFilterRefused, rangeText } from '../lib/ranges';
import { useRumQuery } from '../lib/useRumQuery';
import { QueryBody, VisitorText } from './parts';
import { type SectionProps, loadKey } from './section';
import { SessionsTable } from './tables';

const CountCard = ({
  title,
  rows,
  color,
}: {
  title: string;
  rows: RumCount[] | null;
  color: string;
}): JSX.Element => (
  <Card title={title} subtitle="Times">
    <RankedList
      empty="Not available for this range"
      rows={(rows ?? []).map((row) => ({
        key: row.key,
        label: <VisitorText text={row.key || 'Unknown'} max={60} />,
        value: row.count,
        color,
      }))}
    />
  </Card>
);

export const ErrorDetail = (props: SectionProps & { group: string }): JSX.Element => {
  const { projectId, query, group, onRefresh, onFilter, onOpen } = props;
  const detail = useRumQuery(
    (signal) => rumApi.error(projectId, query, group, signal),
    loadKey(props, group),
  );
  if (!detail.isLoading && isFilterRefused(query, getHttpStatus(detail.error))) {
    return (
      <Alert
        type="info"
        showIcon
        title="Not available with a filter for this range"
        description="Remove the filter or choose 24 hours or less."
        action={
          <Button size="small" onClick={() => onFilter(undefined)}>
            Remove the filter
          </Button>
        }
      />
    );
  }
  return (
    <QueryBody query={detail} onRetry={onRefresh}>
      {({ error, stack, browsers, devices, releases, sessions }) => (
        <>
          <div>
            <h3 className="m-0 font-mono text-sm font-semibold [overflow-wrap:anywhere] text-gray-900 dark:text-gray-50">
              <VisitorText text={errorTitle(error)} max={600} />
            </h3>
            {error.page && (
              <p className="m-0 mt-1 text-[13px] text-gray-500 dark:text-gray-400">
                On <VisitorText text={error.page} />
              </p>
            )}
          </div>
          <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,150px),1fr))] gap-4">
            <KpiTile
              label="Times"
              value={formatNumber(error.count)}
              note={rangeText(query.range)}
            />
            <KpiTile label="Sessions" value={formatNumber(error.sessions)} />
            <KpiTile
              label="First seen"
              value={
                <span className="text-lg">
                  {error.firstSeen ? dateTime(error.firstSeen) : 'Unknown'}
                </span>
              }
              change={error.isNew ? { text: 'New', tone: 'bad' } : undefined}
            />
          </div>
          <Card
            title="Stack"
            subtitle="Shown as the browser reported it. Source maps are not in this version."
          >
            {stack ? (
              <pre
                tabIndex={0}
                aria-label="Stack"
                className="m-0 max-h-80 overflow-auto rounded-xl border border-gray-200 bg-[var(--v2-panel2)] p-3.5 font-mono text-xs leading-relaxed [overflow-wrap:anywhere] whitespace-pre-wrap text-gray-800 dark:border-gray-700 dark:text-gray-100"
              >
                <bdi>{stack}</bdi>
              </pre>
            ) : (
              <p className="m-0 text-sm text-gray-500 dark:text-gray-400">
                The browser didn&apos;t report one.
              </p>
            )}
          </Card>
          <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,210px),1fr))] gap-4">
            <CountCard title="Browsers" rows={browsers} color="var(--v2-blue)" />
            <CountCard title="Devices" rows={devices} color="var(--v2-purple)" />
            <CountCard title="Releases" rows={releases} color="var(--v2-orange)" />
          </div>
          <Card title="Recent sessions with this error">
            <SessionsTable
              compact
              rows={sessions ?? []}
              onOpen={(id) => onOpen({ kind: 'session', id })}
            />
          </Card>
        </>
      )}
    </QueryBody>
  );
};
