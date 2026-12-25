import { Button } from 'antd';
import type { JSX, ReactNode } from 'react';

import {
  type RumFilterType,
  type RumOverview,
  type RumRequestRow,
  type RumShare,
  rumApi,
} from '../../../entity/rum';
import { absoluteChange, relativeChange } from '../../../shared/lib/periodChange';
import { Card, KpiTile, RankedList } from '../../../shared/ui/v2';
import { errorTitle } from '../lib/describeEvent';
import {
  NOT_REPORTED,
  bucketText,
  counted,
  formatMs,
  formatNumber,
  formatPercent,
  formatVital,
  ratio,
} from '../lib/format';
import { PARTIAL_TOTALS } from '../lib/partial';
import { isLongRange, rangeText, valueLabel } from '../lib/ranges';
import { useRumQuery } from '../lib/useRumQuery';
import { LcpChart, ViewsChart } from './charts';
import {
  EmptyCard,
  FilterUnavailable,
  LinkButton,
  type OpenTrace,
  PartialNote,
  QueryBody,
  TraceLink,
  VisitorText,
  VitalCard,
} from './parts';
import { type SectionProps, loadKey } from './section';
import { PagesTable } from './tables';

const DB_IP_URL = 'https://db-ip.com';

const points = (difference: number): string => `${(difference * 100).toFixed(1)} pt`;
const score = (difference: number): string => difference.toFixed(2);

/** Slowest first; pages nobody reported a time for go last. */
const slowestFirst = <T extends { lcp: number | null }>(rows: T[]): T[] =>
  [...rows].sort((a, b) => (b.lcp ?? -1) - (a.lcp ?? -1));

/** Views by browser, device or country; a row narrows the whole page to it. */
const ShareCard = ({
  title,
  type,
  rows,
  total,
  color,
  onPick,
}: {
  title: string;
  type: RumFilterType;
  rows: RumShare[] | null;
  total: number;
  color: string;
  onPick: (type: RumFilterType, value: string) => void;
}): JSX.Element => (
  <Card title={title} subtitle="Page views">
    {rows ? (
      <RankedList
        empty="Nothing in this range"
        rows={rows.map((row) => ({
          key: row.key,
          label: <VisitorText text={valueLabel(type, row.key)} max={60} inButton />,
          value: row.views,
          display: formatPercent(ratio(row.views, total)),
          color,
          onClick: row.key ? () => onPick(type, row.key) : undefined,
        }))}
      />
    ) : (
      <FilterUnavailable />
    )}
  </Card>
);

const RequestsCard = ({
  rows,
  onOpenTrace,
}: {
  rows: RumRequestRow[] | null;
  onOpenTrace: OpenTrace;
}): JSX.Element => (
  <Card title="Slow and failed requests" subtitle="75th percentile">
    {rows ? (
      <RankedList
        empty="No requests in this range"
        rows={rows.map((row) => ({
          key: `${row.method} ${row.url}`,
          label: <VisitorText text={`${row.method} ${row.url}`} max={60} />,
          value: row.p75 ?? 0,
          display: row.p75 === null ? NOT_REPORTED : formatMs(row.p75),
          extra: (
            <>
              {row.failed > 0 && `${formatPercent(ratio(row.failed, row.calls))} failed `}
              <TraceLink request={row} onOpenTrace={onOpenTrace} />
            </>
          ),
          color: 'var(--v2-orange)',
        }))}
      />
    ) : (
      <FilterUnavailable />
    )}
  </Card>
);

/** The five vitals and the totals, against the period before. */
export const Headlines = ({
  data,
  sampleRate,
  approximate,
}: {
  data: RumOverview;
  sampleRate: number;
  approximate: boolean;
}): JSX.Element => {
  const { totals, previous, vitals, previousVitals } = data;
  const errorRate = ratio(totals.errorSessions, totals.sessions);
  const failedRate = ratio(totals.failedRequests, totals.requests);
  const about = approximate ? 'about ' : '';
  return (
    <>
      <section
        aria-label="Core Web Vitals"
        className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,300px),1fr))] gap-4"
      >
        <VitalCard
          vital="lcp"
          meaning="main content shown"
          dist={vitals.lcp}
          change={absoluteChange(vitals.lcp.p75, previousVitals?.lcp.p75, 'down', formatMs)}
        />
        <VitalCard
          vital="inp"
          meaning="response to input"
          dist={vitals.inp}
          change={absoluteChange(vitals.inp.p75, previousVitals?.inp.p75, 'down', formatMs)}
        />
        <VitalCard
          vital="cls"
          meaning="layout shift"
          dist={vitals.cls}
          change={absoluteChange(vitals.cls.p75, previousVitals?.cls.p75, 'down', score)}
          note="From Chrome and Edge only. Firefox and Safari don't report it."
        />
      </section>
      <section
        aria-label="Totals"
        className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,180px),1fr))] gap-4"
      >
        <KpiTile
          label="Page views"
          value={formatNumber(totals.views)}
          note={`from ${sampleRate}% of sessions`}
          change={relativeChange(totals.views, previous?.views, 'neither')}
        />
        <KpiTile
          label="Sessions"
          value={formatNumber(totals.sessions)}
          note={
            totals.sessions > 0
              ? `${about}${(totals.views / totals.sessions).toFixed(1)} pages each`
              : undefined
          }
          change={relativeChange(totals.sessions, previous?.sessions, 'neither')}
        />
        <KpiTile
          label="Sessions with an error"
          value={formatPercent(errorRate)}
          note={`${about}${counted(totals.errorSessions, 'session')}`}
          change={absoluteChange(
            errorRate,
            previous && ratio(previous.errorSessions, previous.sessions),
            'down',
            points,
          )}
        />
        <KpiTile
          label="Failed requests"
          value={formatPercent(failedRate)}
          note={`${formatNumber(totals.failedRequests)} of ${formatNumber(totals.requests)}`}
          change={absoluteChange(
            failedRate,
            previous && ratio(previous.failedRequests, previous.requests),
            'down',
            points,
          )}
        />
        <KpiTile
          label="First paint / server"
          value={
            <span className={vitals.fcp.p75 === null && vitals.ttfb.p75 === null ? 'text-lg' : ''}>
              {vitals.fcp.p75 === null && vitals.ttfb.p75 === null
                ? NOT_REPORTED
                : [vitals.fcp.p75, vitals.ttfb.p75]
                    .map((ms) => (ms === null ? 'n/a' : formatVital('fcp', ms)))
                    .join(' / ')}
            </span>
          }
          note="FCP and TTFB, 75th percentile"
        />
      </section>
    </>
  );
};

export const Charts = ({ data }: { data: RumOverview }): JSX.Element => (
  <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,420px),1fr))] gap-4">
    <Card title="LCP over time" subtitle={`75th percentile, ${bucketText(data.bucketSeconds)}`}>
      <LcpChart data={data} />
    </Card>
    <Card title="Page views" subtitle={bucketText(data.bucketSeconds)}>
      <ViewsChart data={data} />
    </Card>
  </div>
);

interface Props extends SectionProps {
  onShowPages: () => void;
  onShowErrors: () => void;
  /** Shown when nothing has arrived lately. */
  waiting: ReactNode;
}

export const OverviewSection = (props: Props): JSX.Element => {
  const { projectId, app, query, onRefresh, onFilter, onOpen, onOpenTrace } = props;
  const overview = useRumQuery(
    (signal) => rumApi.overview(projectId, query, signal),
    loadKey(props),
  );
  const pick = (type: RumFilterType, value: string) => onFilter({ type, value });

  return (
    <QueryBody query={overview} onRetry={onRefresh}>
      {(data) => {
        const { totals } = data;
        if (totals.views + totals.requests + totals.errorSessions === 0) {
          if (query.filter) {
            return (
              <EmptyCard
                title="No visits match this filter"
                action={<Button onClick={() => onFilter(undefined)}>Show all visitors</Button>}
              >
                Nothing was recorded for it in the {rangeText(query.range)}.
              </EmptyCard>
            );
          }
          if (!app.lastEventAt) return props.waiting;
          return (
            <EmptyCard title="No visits in this range">
              Nothing was recorded in the {rangeText(query.range)}. Try a longer range.
            </EmptyCard>
          );
        }
        return (
          <>
            {data.partial && <PartialNote>{PARTIAL_TOTALS}</PartialNote>}
            <Headlines
              data={data}
              sampleRate={app.sampleRate}
              approximate={isLongRange(query.range)}
            />
            <Charts data={data} />
            <Card
              title="Slowest pages"
              subtitle="Numbers in the page address are grouped, so /products/1842 counts as /products/{id}"
              extra={<LinkButton onClick={props.onShowPages}>All pages</LinkButton>}
            >
              {data.pages ? (
                <PagesTable
                  rows={slowestFirst(data.pages)}
                  onOpen={(page) => onOpen({ kind: 'page', page })}
                />
              ) : (
                <FilterUnavailable />
              )}
            </Card>
            <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,300px),1fr))] gap-4">
              <Card
                title="Top errors"
                subtitle="Sessions affected"
                extra={<LinkButton onClick={props.onShowErrors}>All errors</LinkButton>}
              >
                {data.errors ? (
                  <RankedList
                    empty="No errors in this range"
                    rows={data.errors.map((row) => ({
                      key: row.group,
                      label: <VisitorText text={errorTitle(row)} max={80} inButton />,
                      value: row.sessions,
                      display: formatNumber(row.sessions),
                      color: 'var(--v2-red)',
                      onClick: () => onOpen({ kind: 'error', group: row.group }),
                    }))}
                  />
                ) : (
                  <FilterUnavailable />
                )}
              </Card>
              <RequestsCard rows={data.requests} onOpenTrace={onOpenTrace} />
              <ShareCard
                title="Browsers"
                type="browser"
                rows={data.browsers}
                total={totals.views}
                color="var(--v2-blue)"
                onPick={pick}
              />
              <ShareCard
                title="Devices"
                type="device"
                rows={data.devices}
                total={totals.views}
                color="var(--v2-pink)"
                onPick={pick}
              />
              {app.countryEnabled && (
                <ShareCard
                  title="Countries"
                  type="country"
                  rows={data.countries}
                  total={totals.views}
                  color="var(--v2-purple)"
                  onPick={pick}
                />
              )}
              <Card title="Releases" subtitle="LCP, 75th percentile">
                {data.releases ? (
                  <RankedList
                    empty="No page views in this range"
                    rows={data.releases.map((row) => ({
                      key: row.release,
                      label: <VisitorText text={row.release || 'Not set'} max={60} inButton />,
                      value: row.lcp ?? 0,
                      display: formatVital('lcp', row.lcp),
                      extra: counted(row.views, 'view'),
                      onClick: row.release ? () => pick('release', row.release) : undefined,
                    }))}
                  />
                ) : (
                  <FilterUnavailable />
                )}
              </Card>
            </div>
            {app.countryEnabled && (
              <p className="m-0 text-xs text-gray-500 dark:text-gray-400">
                Countries:{' '}
                <a
                  href={DB_IP_URL}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="text-accent-600 dark:text-accent-400"
                >
                  IP geolocation by DB-IP
                </a>{' '}
                (CC BY 4.0).
              </p>
            )}
          </>
        );
      }}
    </QueryBody>
  );
};
