import { Alert } from 'antd';
import type { JSX } from 'react';

import { type RumLcpParts, type RumPageDetail, type RumRange, rumApi } from '../../../entity/rum';
import { absoluteChange } from '../../../shared/lib/periodChange';
import { Card, RankedList } from '../../../shared/ui/v2';
import { bucketText, counted, formatMs, formatVital } from '../lib/format';
import { PARTIAL_TOTALS } from '../lib/partial';
import { isLongRange, rangeText } from '../lib/ranges';
import { useRumQuery } from '../lib/useRumQuery';
import { LcpChart } from './charts';
import { FilterUnavailable, PartialNote, QueryBody, VisitorText, VitalCard } from './parts';
import { type SectionProps, loadKey } from './section';
import { RequestsTable } from './tables';

const PARTS: { key: keyof RumLcpParts; label: string }[] = [
  { key: 'ttfb', label: 'Server response (TTFB)' },
  { key: 'delay', label: 'Finding the main content' },
  { key: 'load', label: 'Downloading it' },
  { key: 'render', label: 'Drawing it' },
];

const NOT_REPORTED = 'Not reported by the browsers in this range';

const LcpPartsCard = ({
  detail,
  range,
}: {
  detail: RumPageDetail;
  range: RumRange;
}): JSX.Element => {
  const { lcpParts, lcpElement } = detail;
  const known = PARTS.flatMap(({ key, label }) => {
    const value = lcpParts?.[key];
    return value === null || value === undefined ? [] : [{ key, label, value }];
  });
  return (
    <Card
      title="Where the time goes"
      subtitle={
        lcpElement ? (
          <>
            Main content: <VisitorText text={lcpElement} max={80} />
          </>
        ) : (
          'Parts of LCP, 75th percentile'
        )
      }
    >
      {lcpParts ? (
        <RankedList
          empty={NOT_REPORTED}
          rows={known.map((part) => ({
            ...part,
            display: formatMs(part.value),
            color: 'var(--v2-blue)',
          }))}
        />
      ) : (
        <p className="m-0 py-3 text-sm text-gray-500 dark:text-gray-400">
          {isLongRange(range)
            ? 'Not available for this range. Try 24 hours or less.'
            : NOT_REPORTED}
        </p>
      )}
    </Card>
  );
};

export const PageDetail = (props: SectionProps & { page: string }): JSX.Element => {
  const { projectId, page, onRefresh, onOpenTrace } = props;
  // One filter at a time, and here it is the page.
  const query = { ...props.query, filter: undefined };
  const detail = useRumQuery(
    (signal) => rumApi.page(projectId, query, page, signal),
    loadKey({ ...props, query }, page),
  );

  return (
    <QueryBody query={detail} onRetry={onRefresh}>
      {(data) => {
        const { overview } = data;
        const { vitals, previousVitals, totals } = overview;
        return (
          <>
            <p className="m-0 text-[13px] text-gray-500 dark:text-gray-400">
              {counted(totals.views, 'page view')} in {counted(totals.sessions, 'session')},{' '}
              {rangeText(query.range)}
            </p>
            {overview.partial && <PartialNote>{PARTIAL_TOTALS}</PartialNote>}
            {props.query.filter && (
              <Alert
                type="info"
                showIcon
                title="This shows every visitor to the page. Only one filter works at a time."
              />
            )}
            <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,240px),1fr))] gap-4">
              <VitalCard
                vital="lcp"
                meaning=""
                dist={vitals.lcp}
                change={absoluteChange(vitals.lcp.p75, previousVitals?.lcp.p75, 'down', formatMs)}
              />
              <VitalCard
                vital="inp"
                meaning=""
                dist={vitals.inp}
                change={absoluteChange(vitals.inp.p75, previousVitals?.inp.p75, 'down', formatMs)}
              />
              <VitalCard
                vital="cls"
                meaning=""
                dist={vitals.cls}
                note="From Chrome and Edge only"
                change={absoluteChange(vitals.cls.p75, previousVitals?.cls.p75, 'down', (value) =>
                  value.toFixed(2),
                )}
              />
            </div>
            <Card
              title="LCP over time"
              subtitle={`75th percentile, ${bucketText(overview.bucketSeconds)}`}
            >
              <LcpChart data={overview} />
            </Card>
            <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,380px),1fr))] gap-4">
              <LcpPartsCard detail={data} range={query.range} />
              <Card title="By release" subtitle="LCP. Compare before and after a deploy">
                {overview.releases ? (
                  <RankedList
                    empty="No page views in this range"
                    rows={overview.releases.map((row) => ({
                      key: row.release,
                      label: <VisitorText text={row.release || 'Not set'} max={60} />,
                      value: row.lcp ?? 0,
                      display: formatVital('lcp', row.lcp),
                      extra: counted(row.views, 'view'),
                      color: 'var(--v2-orange)',
                    }))}
                  />
                ) : (
                  <FilterUnavailable />
                )}
              </Card>
            </div>
            <Card title="Requests from this page">
              {data.requests ? (
                <RequestsTable rows={data.requests} onOpenTrace={onOpenTrace} />
              ) : isLongRange(query.range) ? (
                <FilterUnavailable />
              ) : (
                <p className="m-0 text-sm text-gray-500 dark:text-gray-400">Not available.</p>
              )}
            </Card>
          </>
        );
      }}
    </QueryBody>
  );
};
