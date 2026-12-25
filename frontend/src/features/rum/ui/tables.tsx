import { Table } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import type { JSX, ReactNode } from 'react';

import type { RumErrorRow, RumPageRow, RumRequestRow, RumSessionRow } from '../../../entity/rum';
import type { WebVitalKey } from '../../../shared/lib/webVitals';
import { ChangePill } from '../../../shared/ui/v2';
import { errorTitle } from '../lib/describeEvent';
import {
  NOT_REPORTED,
  dateTime,
  formatLength,
  formatMs,
  formatNumber,
  formatPercent,
  ratio,
} from '../lib/format';
import { valueLabel, visitorText } from '../lib/ranges';
import { type OpenTrace, TraceLink, VisitorText, VitalValue } from './parts';

const HEAD_CELL = { whiteSpace: 'nowrap' as const };

/**
 * The row's own button. It has no handler: its click, from the mouse or the keyboard,
 * bubbles to the row, which opens the detail.
 */
const RowButton = ({ children }: { children: ReactNode }): JSX.Element => (
  <button
    type="button"
    className="focus-visible:outline-accent-500 cursor-pointer border-0 bg-transparent p-0 text-left text-[var(--v2-accent)] focus-visible:outline-2"
  >
    {children}
  </button>
);

const opens = <T,>(onOpen: (row: T) => void) => ({
  onRow: (row: T) => ({ onClick: () => onOpen(row), className: 'cursor-pointer' }),
});

const Muted = ({ children }: { children: ReactNode }): JSX.Element => (
  <span className="text-gray-500 dark:text-gray-400">{children}</span>
);

const vitalColumn = (
  vital: WebVitalKey & keyof RumPageRow,
  title: string,
): ColumnsType<RumPageRow>[number] => ({
  title,
  key: vital,
  align: 'right',
  onHeaderCell: () => ({ style: HEAD_CELL }),
  render: (_, row) => <VitalValue vital={vital} value={row[vital]} />,
});

const pageColumns = (withServer: boolean): ColumnsType<RumPageRow> => [
  {
    title: 'Page',
    key: 'page',
    render: (_, row) => (
      <RowButton>
        <VisitorText text={row.page} max={90} mono inButton />
      </RowButton>
    ),
  },
  { title: 'Views', key: 'views', align: 'right', render: (_, row) => formatNumber(row.views) },
  vitalColumn('lcp', 'LCP'),
  vitalColumn('inp', 'INP'),
  vitalColumn('cls', 'CLS'),
  ...(withServer ? [vitalColumn('ttfb', 'Server')] : []),
  {
    title: 'Error sessions',
    key: 'errorSessions',
    align: 'right',
    onHeaderCell: () => ({ style: HEAD_CELL }),
    render: (_, row) => formatNumber(row.errorSessions),
  },
];

export const PagesTable = ({
  rows,
  other,
  withServer = false,
  pageSize,
  onOpen,
}: {
  rows: RumPageRow[];
  other?: RumPageRow | null;
  withServer?: boolean;
  pageSize?: number;
  onOpen: (page: string) => void;
}): JSX.Element => {
  const columns = pageColumns(withServer);
  return (
    <Table<RumPageRow>
      rowKey="page"
      size="small"
      columns={columns}
      dataSource={rows}
      pagination={pageSize && rows.length > pageSize ? { pageSize, showSizeChanger: false } : false}
      scroll={{ x: 720 }}
      locale={{ emptyText: 'No pages in this range' }}
      {...opens<RumPageRow>((row) => onOpen(row.page))}
      summary={
        other
          ? () => (
              <Table.Summary.Row>
                <Table.Summary.Cell index={0}>
                  <Muted>Other pages</Muted>
                </Table.Summary.Cell>
                {columns.slice(1).map((column, i) => (
                  <Table.Summary.Cell key={String(column.key)} index={i + 1} align="right">
                    {column.render?.(undefined, other, -1) as ReactNode}
                  </Table.Summary.Cell>
                ))}
              </Table.Summary.Row>
            )
          : undefined
      }
    />
  );
};

const ERROR_COLUMNS: ColumnsType<RumErrorRow> = [
  {
    title: 'Error',
    key: 'error',
    render: (_, row) => (
      <RowButton>
        <VisitorText text={errorTitle(row)} max={140} mono inButton />
      </RowButton>
    ),
  },
  {
    title: 'Page',
    key: 'page',
    render: (_, row) => (row.page ? <VisitorText text={row.page} max={60} mono /> : 'Several'),
  },
  { title: 'Times', key: 'count', align: 'right', render: (_, row) => formatNumber(row.count) },
  {
    title: 'Sessions',
    key: 'sessions',
    align: 'right',
    render: (_, row) => formatNumber(row.sessions),
  },
  {
    title: 'First seen',
    key: 'firstSeen',
    render: (_, row) => (
      <span className="whitespace-nowrap">
        {row.firstSeen ? dateTime(row.firstSeen) : <Muted>Unknown</Muted>}
      </span>
    ),
  },
  {
    title: 'Status',
    key: 'status',
    render: (_, row) => (row.isNew ? <ChangePill text="New" tone="bad" /> : null),
  },
];

export const ErrorsTable = ({
  rows,
  onOpen,
}: {
  rows: RumErrorRow[];
  onOpen: (group: string) => void;
}): JSX.Element => (
  <Table<RumErrorRow>
    rowKey="group"
    size="small"
    columns={ERROR_COLUMNS}
    dataSource={rows}
    pagination={rows.length > 25 ? { pageSize: 25, showSizeChanger: false } : false}
    scroll={{ x: 820 }}
    locale={{ emptyText: 'No errors in this range' }}
    {...opens<RumErrorRow>((row) => onOpen(row.group))}
  />
);

const sessionColumns = (compact: boolean): ColumnsType<RumSessionRow> => [
  {
    title: 'Session',
    key: 'id',
    render: (_, row) => (
      <RowButton>
        <span className="font-mono text-[12.5px]">{row.id.slice(0, 6)}</span>
      </RowButton>
    ),
  },
  {
    title: 'Started',
    key: 'startedAt',
    render: (_, row) => <span className="whitespace-nowrap">{dateTime(row.startedAt)}</span>,
  },
  ...(compact
    ? []
    : ([
        {
          title: 'Length',
          key: 'duration',
          align: 'right',
          render: (_, row) => (
            <span className="whitespace-nowrap">{formatLength(row.durationMs)}</span>
          ),
        },
        { title: 'Pages', key: 'views', align: 'right', render: (_, row) => row.views },
        { title: 'Errors', key: 'errors', align: 'right', render: (_, row) => row.errors },
      ] satisfies ColumnsType<RumSessionRow>)),
  {
    title: 'Browser',
    key: 'browser',
    render: (_, row) => (
      <VisitorText text={visitorText({ browser: row.browser, device: row.device })} max={60} />
    ),
  },
  {
    title: 'Country',
    key: 'country',
    render: (_, row) => (row.country ? valueLabel('country', row.country) : <Muted>Unknown</Muted>),
  },
];

export const SessionsTable = ({
  rows,
  compact = false,
  onOpen,
}: {
  rows: RumSessionRow[];
  compact?: boolean;
  onOpen: (id: string) => void;
}): JSX.Element => (
  <Table<RumSessionRow>
    rowKey="id"
    size="small"
    columns={sessionColumns(compact)}
    dataSource={rows}
    pagination={false}
    scroll={{ x: compact ? 480 : 760 }}
    locale={{ emptyText: 'No sessions in this range' }}
    {...opens<RumSessionRow>((row) => onOpen(row.id))}
  />
);

const isOtherSite = (url: string): boolean => /^https?:/i.test(url);

export const RequestsTable = ({
  rows,
  onOpenTrace,
}: {
  rows: RumRequestRow[];
  onOpenTrace: OpenTrace;
}): JSX.Element => {
  const columns: ColumnsType<RumRequestRow> = [
    {
      title: 'Request',
      key: 'request',
      render: (_, row) => <VisitorText text={`${row.method} ${row.url}`} max={100} mono />,
    },
    { title: 'Calls', key: 'calls', align: 'right', render: (_, row) => formatNumber(row.calls) },
    {
      title: 'Time',
      key: 'p75',
      align: 'right',
      render: (_, row) => (row.p75 === null ? <Muted>{NOT_REPORTED}</Muted> : formatMs(row.p75)),
    },
    {
      title: 'Failed',
      key: 'failed',
      align: 'right',
      render: (_, row) => formatPercent(ratio(row.failed, row.calls)),
    },
    {
      title: 'Backend',
      key: 'trace',
      render: (_, row) =>
        row.traceId && row.traceAt ? (
          <TraceLink request={row} onOpenTrace={onOpenTrace} />
        ) : (
          <Muted>{isOtherSite(row.url) ? 'Other site' : 'No trace'}</Muted>
        ),
    },
  ];
  return (
    <Table<RumRequestRow>
      rowKey={(row) => `${row.method} ${row.url}`}
      size="small"
      columns={columns}
      dataSource={rows}
      pagination={false}
      scroll={{ x: 620 }}
      locale={{ emptyText: 'No requests in this range' }}
    />
  );
};
