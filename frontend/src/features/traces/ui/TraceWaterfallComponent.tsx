import { CaretDownOutlined, CaretRightOutlined } from '@ant-design/icons';
import { useVirtualizer } from '@tanstack/react-virtual';
import React, { memo, useCallback, useMemo, useRef, useState } from 'react';

import type { Span } from '../../../entity/traces';
import { VIRTUALIZE_AFTER_ROWS, type WaterfallRow, buildWaterfallRows } from '../lib/waterfall';
import { formatDurationMs, useServiceColor } from './traceColors';

interface Props {
  spans: Span[];
  /** Width of the service + span name column; narrower in a small side panel. */
  nameColumnWidth?: number;
}

// A collapsed row (min-h-7 plus the 2 px gap); expanded rows are measured.
const ROW_HEIGHT_PX = 30;
// The scroll box of a long trace; a little over 20 rows.
const VIEWPORT_HEIGHT_PX = 640;

interface RowProps {
  row: WaterfallRow;
  isExpanded: boolean;
  color: string;
  nameColumnWidth: number;
  onToggle: (spanId: string) => void;
}

const SpanDetails = ({ span }: { span: Span }): React.JSX.Element => (
  <div className="mt-1 mb-2 ml-[18px] flex flex-col gap-2 rounded-xl bg-[var(--v2-panel2)] px-3 py-2.5 text-xs text-gray-800 dark:text-gray-100">
    <dl className="m-0 grid grid-cols-[110px_minmax(0,1fr)] gap-x-3 gap-y-1">
      <dt className="text-gray-500 dark:text-gray-400">Span ID</dt>
      <dd className="m-0 font-mono break-all">{span.spanId}</dd>
      <dt className="text-gray-500 dark:text-gray-400">Trace ID</dt>
      <dd className="m-0 font-mono break-all">{span.traceId}</dd>
      <dt className="text-gray-500 dark:text-gray-400">Kind</dt>
      <dd className="m-0">{span.kind || '-'}</dd>
      {span.statusMessage && (
        <>
          <dt className="text-gray-500 dark:text-gray-400">Status message</dt>
          <dd className="m-0 text-[var(--v2-red)]">{span.statusMessage}</dd>
        </>
      )}
    </dl>

    {span.attributes && Object.keys(span.attributes).length > 0 && (
      <div>
        <div className="mb-1 font-semibold text-gray-700 dark:text-gray-200">Attributes</div>
        <dl className="m-0 grid grid-cols-[minmax(0,200px)_minmax(0,1fr)] gap-x-3 gap-y-0.5">
          {Object.entries(span.attributes).map(([key, value]) => (
            <React.Fragment key={key}>
              <dt className="truncate font-mono text-gray-500 dark:text-gray-400">{key}</dt>
              <dd className="m-0 truncate font-mono" title={String(value)}>
                {String(value)}
              </dd>
            </React.Fragment>
          ))}
        </dl>
      </div>
    )}

    {span.events && span.events.length > 0 && (
      <div>
        <div className="mb-1 font-semibold text-gray-700 dark:text-gray-200">Events</div>
        {span.events.map((event, i) => (
          <div key={i} className="mb-1">
            <span className="font-semibold">{event.name}</span>
            {event.attributes &&
              Object.entries(event.attributes).map(([key, value]) => (
                <div key={key} className="ml-3 text-gray-500 dark:text-gray-400">
                  {key}: <span className="font-mono">{String(value)}</span>
                </div>
              ))}
          </div>
        ))}
      </div>
    )}
  </div>
);

// Memoized: opening one span re-renders two rows, not the whole trace.
const SpanRowView = memo(function SpanRowView({
  row,
  isExpanded,
  color,
  nameColumnWidth,
  onToggle,
}: RowProps): React.JSX.Element {
  const { span, depth, leftPct, widthPct } = row;
  const isError = span.statusCode === 'ERROR';

  return (
    <div className="flex flex-col pb-0.5">
      <button
        type="button"
        aria-expanded={isExpanded}
        className={`flex min-h-7 w-full cursor-pointer items-center gap-2 rounded-md border-0 px-1 text-left ${
          isExpanded
            ? 'bg-[var(--v2-ok-soft)]'
            : 'bg-transparent hover:bg-gray-100 dark:hover:bg-gray-700/60'
        }`}
        onClick={() => onToggle(span.spanId)}
      >
        <span
          className="flex shrink-0 items-center gap-1.5 overflow-hidden whitespace-nowrap"
          style={{ width: nameColumnWidth, paddingLeft: depth * 14 }}
        >
          {isExpanded ? (
            <CaretDownOutlined className="shrink-0 text-gray-400 dark:text-gray-400" />
          ) : (
            <CaretRightOutlined className="shrink-0 text-gray-400 dark:text-gray-400" />
          )}
          <span className="h-2 w-2 shrink-0 rounded-full" style={{ backgroundColor: color }} />
          <span className="truncate text-xs text-gray-500 dark:text-gray-400">
            {span.serviceName}
          </span>
          <span className="truncate text-[12.5px] text-gray-800 dark:text-gray-100">
            {span.name}
          </span>
          {isError && (
            <span className="shrink-0 rounded-full bg-red-500/15 px-1.5 text-[10.5px] text-[var(--v2-red)]">
              error
            </span>
          )}
        </span>

        <span className="relative h-3.5 grow">
          <span
            className="absolute top-0.5 bottom-0.5 rounded"
            style={{
              left: `${leftPct}%`,
              width: `${widthPct}%`,
              backgroundColor: isError ? 'var(--v2-red)' : color,
              opacity: 0.85,
            }}
            title={`${formatDurationMs(span.durationMs)}`}
          />
        </span>

        <span className="w-[70px] shrink-0 text-right font-mono text-[11.5px] text-gray-500 dark:text-gray-400">
          {formatDurationMs(span.durationMs)}
        </span>
      </button>

      {isExpanded && <SpanDetails span={span} />}
    </div>
  );
});

export const TraceWaterfallComponent = ({
  spans,
  nameColumnWidth = 300,
}: Props): React.JSX.Element => {
  const serviceColor = useServiceColor();
  const [expandedSpanId, setExpandedSpanId] = useState<string | null>(null);
  const scrollRef = useRef<HTMLDivElement>(null);

  const rows = useMemo(() => buildWaterfallRows(spans), [spans]);
  const isVirtual = rows.length > VIRTUALIZE_AFTER_ROWS;

  const toggle = useCallback(
    (spanId: string) => setExpandedSpanId((current) => (current === spanId ? null : spanId)),
    [],
  );

  // eslint-disable-next-line react-hooks/incompatible-library
  const virtualizer = useVirtualizer({
    count: isVirtual ? rows.length : 0,
    getScrollElement: () => scrollRef.current,
    estimateSize: () => ROW_HEIGHT_PX,
    getItemKey: (index) => rows[index]?.span.spanId ?? index,
    overscan: 12,
    // Draws the first screenful before the box is measured.
    initialRect: { width: 0, height: VIEWPORT_HEIGHT_PX },
  });

  // Only the rows in view exist, so Tab and the arrow keys would stop at the last one drawn:
  // move to the next span ourselves, scrolling it in first.
  const focusRow = (index: number, attempts = 10) => {
    const button = scrollRef.current?.querySelector<HTMLButtonElement>(
      `[data-index="${index}"] button`,
    );
    // Drawn already (the next row usually is): focusing scrolls it into view.
    if (button) {
      button.focus();
      return;
    }
    if (attempts === 10) virtualizer.scrollToIndex(index, { align: 'auto' });
    if (attempts > 0) requestAnimationFrame(() => focusRow(index, attempts - 1));
  };

  const onRowKeyDown = (event: React.KeyboardEvent<HTMLDivElement>) => {
    const row = (event.target as HTMLElement).closest<HTMLElement>('[data-index]');
    if (!row) return;
    const index = Number(row.dataset.index);
    const last = rows.length - 1;
    const target =
      event.key === 'ArrowDown' || (event.key === 'Tab' && !event.shiftKey)
        ? index + 1
        : event.key === 'ArrowUp' || (event.key === 'Tab' && event.shiftKey)
          ? index - 1
          : event.key === 'Home'
            ? 0
            : event.key === 'End'
              ? last
              : undefined;
    // Tab past the first or last span leaves the waterfall as usual.
    if (target === undefined || target < 0 || target > last) return;
    event.preventDefault();
    focusRow(target);
  };

  if (spans.length === 0) {
    return (
      <div className="py-8 text-center text-gray-400 dark:text-gray-400">
        No spans in this trace
      </div>
    );
  }

  const renderRow = (row: WaterfallRow) => (
    <SpanRowView
      row={row}
      isExpanded={expandedSpanId === row.span.spanId}
      color={serviceColor(row.span.serviceName)}
      nameColumnWidth={nameColumnWidth}
      onToggle={toggle}
    />
  );

  if (!isVirtual) {
    return (
      <div className="w-full overflow-x-auto">
        <div className="flex min-w-[520px] flex-col">
          {rows.map((row) => (
            <React.Fragment key={row.span.spanId}>{renderRow(row)}</React.Fragment>
          ))}
        </div>
      </div>
    );
  }

  return (
    <div
      ref={scrollRef}
      className="w-full overflow-auto"
      style={{ maxHeight: VIEWPORT_HEIGHT_PX }}
      data-testid="trace-waterfall-scroll"
      onKeyDown={onRowKeyDown}
    >
      <div className="relative min-w-[520px]" style={{ height: virtualizer.getTotalSize() }}>
        {virtualizer.getVirtualItems().map((item) => (
          <div
            key={item.key}
            data-index={item.index}
            ref={virtualizer.measureElement}
            className="absolute top-0 left-0 w-full"
            style={{ transform: `translateY(${item.start}px)` }}
          >
            {renderRow(rows[item.index])}
          </div>
        ))}
      </div>
    </div>
  );
};
