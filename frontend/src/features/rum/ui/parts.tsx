import { LoadingOutlined } from '@ant-design/icons';
import { Alert, Button, Spin, Tooltip } from 'antd';
import type { JSX, ReactNode } from 'react';

import type { RumDist, RumRequestRow } from '../../../entity/rum';
import type { Change } from '../../../shared/lib/periodChange';
import {
  type VitalRating,
  WEB_VITALS,
  type WebVitalKey,
  rateVital,
} from '../../../shared/lib/webVitals';
import { Card, ChangePill } from '../../../shared/ui/v2';
import { NOT_REPORTED, formatVital, shorten, splitPercents } from '../lib/format';

export type OpenTrace = (traceId: string, at: string) => void;

const MUTED = 'text-xs text-gray-500 dark:text-gray-400';

const RATING_TEXT: Record<VitalRating, string> = {
  good: 'text-[var(--v2-green)]',
  'needs improvement': 'text-amber-700 dark:text-amber-400',
  poor: 'text-[var(--v2-red)]',
};

/**
 * Text a visitor's browser sent. Only ever shown as text: isolated so right-to-left marks
 * can't reorder what is around it, and cut to max with the rest in a tooltip.
 */
export const VisitorText = ({
  text,
  max = 120,
  mono,
  inButton,
}: {
  text: string;
  max?: number;
  mono?: boolean;
  /** Inside a button that opens the full text: not a tab stop of its own. */
  inButton?: boolean;
}): JSX.Element => {
  const cut = shorten(text, max);
  const cls = `min-w-0 [overflow-wrap:anywhere] whitespace-normal ${mono ? 'font-mono text-[12.5px]' : ''}`;
  if (cut === text) return <bdi className={cls}>{text}</bdi>;
  return (
    <Tooltip
      title={<bdi className="[overflow-wrap:anywhere]">{text}</bdi>}
      trigger={['hover', 'focus']}
    >
      <bdi className={cls} tabIndex={inButton ? undefined : 0}>
        {cut}
      </bdi>
    </Tooltip>
  );
};

/** A vital in a table: coloured, with the rating also in words for screen readers and on hover. */
export const VitalValue = ({
  vital,
  value,
}: {
  vital: WebVitalKey;
  value: number | null;
}): JSX.Element => {
  if (value === null) return <span className={MUTED}>{NOT_REPORTED}</span>;
  const rating = rateVital(vital, value);
  return (
    <span
      title={rating}
      className={rating === 'good' ? '' : `font-semibold ${RATING_TEXT[rating]}`}
    >
      {formatVital(vital, value)}
      <span className="sr-only">, {rating}</span>
    </span>
  );
};

const SplitBar = ({ dist }: { dist: RumDist }): JSX.Element | null => {
  const split = splitPercents(dist);
  if (!split) return null;
  const text = `${split.good}% good · ${split.needsImprovement}% needs improvement · ${split.poor}% poor`;
  return (
    <>
      <span className="flex h-1.5 gap-0.5 overflow-hidden rounded-full" aria-hidden="true">
        <span className="bg-[var(--v2-green)]" style={{ width: `${split.good}%` }} />
        <span className="bg-[var(--v2-orange)]" style={{ width: `${split.needsImprovement}%` }} />
        <span className="bg-[var(--v2-red)]" style={{ width: `${split.poor}%` }} />
      </span>
      <span className={MUTED}>{text}</span>
    </>
  );
};

/** One Core Web Vital at the 75th percentile, with how its page views were spread. */
export const VitalCard = ({
  vital,
  meaning,
  dist,
  change,
  note,
}: {
  vital: WebVitalKey;
  meaning: string;
  dist: RumDist;
  change?: Change;
  note?: string;
}): JSX.Element => {
  const { label, name } = WEB_VITALS[vital];
  const rating = dist.p75 === null ? undefined : rateVital(vital, dist.p75);
  return (
    <div className="flex min-w-0 flex-col gap-2 rounded-2xl border border-gray-200 bg-white p-4 dark:border-gray-700 dark:bg-gray-800">
      <span className="flex items-start justify-between gap-2 text-sm text-gray-500 dark:text-gray-400">
        <span title={name}>
          <strong className="font-semibold text-gray-900 dark:text-gray-50">{label}</strong>{' '}
          {meaning}
        </span>
        {change && <ChangePill text={change.text} tone={change.tone} />}
      </span>
      {rating ? (
        <span className="flex flex-wrap items-baseline gap-x-2.5">
          <span className="text-[28px] leading-none font-semibold text-gray-900 dark:text-gray-50">
            {formatVital(vital, dist.p75)}
          </span>
          <span className={`text-[13px] font-semibold ${RATING_TEXT[rating]}`}>{rating}</span>
        </span>
      ) : (
        <span className="text-lg leading-7 font-semibold text-gray-500 dark:text-gray-400">
          {NOT_REPORTED}
        </span>
      )}
      <SplitBar dist={dist} />
      {note && <span className={MUTED}>{note}</span>}
    </div>
  );
};

/** The accent colour: the default link blue is too dark on dark cards. */
export const LinkButton = ({
  onClick,
  children,
}: {
  onClick: () => void;
  children: ReactNode;
}): JSX.Element => (
  <Button type="link" size="small" className="!px-0 !text-[var(--v2-accent)]" onClick={onClick}>
    {children}
  </Button>
);

/** The backend work behind a request, when its trace is known. */
export const TraceLink = ({
  request,
  onOpenTrace,
}: {
  request: Pick<RumRequestRow, 'traceId' | 'traceAt'>;
  onOpenTrace: OpenTrace;
}): JSX.Element | null => {
  const { traceId, traceAt } = request;
  if (!traceId || !traceAt) return null;
  return <LinkButton onClick={() => onOpenTrace(traceId, traceAt)}>Open trace</LinkButton>;
};

/** Above numbers that don't cover everything in the range. */
export const PartialNote = ({ children }: { children: ReactNode }): JSX.Element => (
  <p className={`m-0 ${MUTED}`}>{children}</p>
);

/** Why a list is missing rather than empty: summaries can't be filtered. */
export const FilterUnavailable = (): JSX.Element => (
  <p className="m-0 py-3 text-sm text-gray-500 dark:text-gray-400">
    Not available for this range. Filters need a range up to 24 hours.
  </p>
);

export const EmptyCard = ({
  title,
  children,
  action,
}: {
  title: string;
  children: ReactNode;
  action?: ReactNode;
}): JSX.Element => (
  <Card
    className="items-center px-5 py-10 text-center"
    bodyClassName="flex flex-col items-center gap-3"
  >
    <strong className="text-base font-semibold text-gray-900 dark:text-gray-50">{title}</strong>
    <p className="m-0 max-w-[60ch] text-sm text-gray-600 dark:text-gray-300">{children}</p>
    {action}
  </Card>
);

/** Spinner on the first load, the error with a retry, or the answer (dimmed while it reloads). */
export const QueryBody = <T,>({
  query,
  onRetry,
  children,
}: {
  query: { data: T | null; error: Error | null; isLoading: boolean };
  onRetry: () => void;
  children: (data: T) => ReactNode;
}): JSX.Element => {
  if (query.data) {
    return (
      <div
        aria-busy={query.isLoading}
        className={`flex flex-col gap-4 ${query.isLoading ? 'opacity-60' : ''}`}
      >
        {children(query.data)}
      </div>
    );
  }
  if (query.error && !query.isLoading) {
    return (
      <Alert
        type="error"
        showIcon
        title="Couldn't load this"
        description={query.error.message}
        action={
          <Button size="small" onClick={onRetry}>
            Try again
          </Button>
        }
      />
    );
  }
  return (
    <div className="flex justify-center p-12" role="status" aria-label="Loading">
      <Spin indicator={<LoadingOutlined spin />} />
    </div>
  );
};
