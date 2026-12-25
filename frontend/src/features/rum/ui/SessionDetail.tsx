import dayjs from 'dayjs';
import type { JSX } from 'react';

import { type RumSessionEvent, rumApi } from '../../../entity/rum';
import { rateVital } from '../../../shared/lib/webVitals';
import { Card, KpiTile } from '../../../shared/ui/v2';
import { type EventTone, describeEvent, isFailedRequest } from '../lib/describeEvent';
import { counted, dateTime, formatLength, formatNumber } from '../lib/format';
import { visitorText } from '../lib/ranges';
import { useRumQuery } from '../lib/useRumQuery';
import { LinkButton, type OpenTrace, QueryBody, TraceLink, VisitorText } from './parts';
import { type Detail, type SectionProps, loadKey } from './section';

const DOT: Record<EventTone, string> = {
  good: 'bg-[var(--v2-green)]',
  warn: 'bg-[var(--v2-orange)]',
  bad: 'bg-[var(--v2-red)]',
  neutral: 'bg-gray-400 dark:bg-gray-500',
};

export const Timeline = ({
  events,
  onOpen,
  onOpenTrace,
}: {
  events: RumSessionEvent[];
  onOpen: (detail: Detail) => void;
  onOpenTrace: OpenTrace;
}): JSX.Element => (
  <ol className="m-0 list-none p-0">
    {events.map((event, i) => {
      const { text, note, tone } = describeEvent(event);
      const { group } = event;
      return (
        <li
          key={`${event.at} ${i}`}
          className="grid grid-cols-[64px_10px_minmax(0,1fr)] items-start gap-3 border-b border-gray-200 py-2.5 last:border-b-0 dark:border-gray-700"
        >
          <time
            dateTime={event.at}
            className="font-mono text-xs leading-5 text-gray-500 dark:text-gray-400"
          >
            {dayjs(event.at).format('HH:mm:ss')}
          </time>
          <span aria-hidden="true" className={`mt-[5px] h-2.5 w-2.5 rounded-full ${DOT[tone]}`} />
          <span className="flex min-w-0 flex-wrap items-baseline justify-between gap-x-3 gap-y-1 text-sm">
            <VisitorText text={text} max={200} />
            <span className="flex items-baseline gap-3 text-[13px] text-gray-500 dark:text-gray-400">
              {note}
              <TraceLink
                request={{ traceId: event.traceId, traceAt: event.at }}
                onOpenTrace={onOpenTrace}
              />
              {event.type === 'error' && group && (
                <LinkButton onClick={() => onOpen({ kind: 'error', group })}>Open error</LinkButton>
              )}
            </span>
          </span>
        </li>
      );
    })}
  </ol>
);

export const SessionDetail = (props: SectionProps & { sessionId: string }): JSX.Element => {
  const { projectId, sessionId, onRefresh, onOpen, onOpenTrace } = props;
  // The whole session, whatever the list was filtered by.
  const query = { ...props.query, filter: undefined };
  const detail = useRumQuery(
    (signal) => rumApi.session(projectId, query, sessionId, signal),
    loadKey({ ...props, query }, sessionId),
  );
  return (
    <QueryBody query={detail} onRetry={onRefresh}>
      {({ session, truncated, ...data }) => {
        const events = data.events ?? [];
        const slow = events.filter(
          (e) => e.type === 'view' && e.lcp !== null && rateVital('lcp', e.lcp) === 'poor',
        ).length;
        const failed = events.filter(
          (e) => e.type === 'request' && isFailedRequest(e.status),
        ).length;
        const end = dayjs(session.startedAt).add(session.durationMs, 'millisecond');
        return (
          <>
            <p className="m-0 text-[13px] text-gray-500 dark:text-gray-400">
              <VisitorText text={visitorText(session)} />
              {session.release && (
                <>
                  , release <VisitorText text={session.release} />
                </>
              )}
            </p>
            <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,150px),1fr))] gap-4">
              <KpiTile
                label="Length"
                value={<span className="text-xl">{formatLength(session.durationMs)}</span>}
                note={`${dateTime(session.startedAt)} to ${end.format('HH:mm')}`}
              />
              <KpiTile
                label="Pages"
                value={formatNumber(session.views)}
                note={slow ? `${slow} slow` : undefined}
              />
              <KpiTile
                label="Errors"
                value={formatNumber(session.errors)}
                note={failed ? counted(failed, 'failed request') : undefined}
              />
            </div>
            <Card
              title="What happened"
              subtitle="“Open trace” shows the backend work behind that request"
            >
              <Timeline events={events} onOpen={onOpen} onOpenTrace={onOpenTrace} />
              {truncated && (
                <p className="m-0 mt-2 text-xs text-gray-500 dark:text-gray-400">
                  Showing the first {counted(events.length, 'event')}.
                </p>
              )}
            </Card>
          </>
        );
      }}
    </QueryBody>
  );
};
