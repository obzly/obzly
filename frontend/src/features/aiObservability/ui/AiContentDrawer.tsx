import { LoadingOutlined } from '@ant-design/icons';
import { Alert, App, Drawer, Spin, Tag } from 'antd';
import React, { useEffect, useState } from 'react';

import { type AiContentField, type AiContentItem, aiBudgetsApi } from '../../../entity/aiUsage';
import { formatTime } from '../lib/format';

interface Props {
  projectId: string;
  traceId: string;
  /** The call to show first; the trace's other kept calls follow. */
  spanId?: string;
  at: number;
  onClose: () => void;
}

const FIELD_LABELS: Record<AiContentField, string> = {
  content_system: 'System instructions',
  content_input: 'Input',
  content_output: 'Output',
  content_tool_arguments: 'Tool arguments',
  content_tool_result: 'Tool result',
  content_tools: 'Tool definitions',
};

const FIELD_ORDER = Object.keys(FIELD_LABELS) as AiContentField[];

const HOUR = 3_600_000;

/** Pretty-prints JSON message lists; anything else as sent. */
const display = (text: string): string => {
  const trimmed = text.trim();
  if (!trimmed.startsWith('[') && !trimmed.startsWith('{')) return text;
  try {
    return JSON.stringify(JSON.parse(trimmed), null, 2);
  } catch {
    return text;
  }
};

export const AiContentDrawer = ({
  projectId,
  traceId,
  spanId,
  at,
  onClose,
}: Props): React.JSX.Element => {
  const { message } = App.useApp();

  const [items, setItems] = useState<AiContentItem[] | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;
    aiBudgetsApi
      .getContent(projectId, {
        traceId,
        from: new Date(at - 6 * HOUR).toISOString(),
        to: new Date(at + 6 * HOUR).toISOString(),
      })
      .then((response) => {
        if (cancelled) return;
        const first = response.items.filter((item) => item.spanId === spanId);
        const rest = response.items.filter((item) => item.spanId !== spanId);
        setItems([...first, ...rest]);
      })
      .catch((e: Error) => {
        if (cancelled) return;
        setError(e.message);
        message.error(e.message);
      });
    return () => {
      cancelled = true;
    };
  }, [projectId, traceId, spanId, at]);

  return (
    <Drawer open width={720} title="Prompt and response" onClose={onClose}>
      <div className="flex flex-col gap-4">
        <p className="m-0 text-xs text-gray-500 dark:text-gray-400">
          Trace <span className="font-mono">{traceId}</span>. Reading content is recorded in the
          audit log.
        </p>
        {error && <Alert type="error" showIcon title={error} />}
        {!items && !error && (
          <div className="flex justify-center p-8">
            <Spin indicator={<LoadingOutlined spin />} />
          </div>
        )}
        {items && items.length === 0 && (
          <Alert
            type="info"
            showIcon
            title="Nothing kept for this trace: it was outside the sample, sent before capture was on, or past the retention."
          />
        )}
        {items?.map((item) => (
          <section
            key={`${item.spanId}/${item.timestamp}/${item.eventName}`}
            aria-label={`${item.operation || item.eventName} ${item.model}`}
            className="flex flex-col gap-2 rounded-lg border border-gray-200 p-3 dark:border-gray-700"
          >
            <div className="flex flex-wrap items-center gap-2 text-xs text-gray-500 dark:text-gray-400">
              <span className="font-mono tabular-nums">{formatTime(item.timestamp)}</span>
              {item.service && (
                <span className="font-medium text-gray-900 dark:text-gray-50">{item.service}</span>
              )}
              {(item.operation || item.eventName) && (
                <span className="font-mono">{item.operation || item.eventName}</span>
              )}
              {item.model && <span className="font-mono">{item.model}</span>}
              {item.agent && <Tag>agent {item.agent}</Tag>}
              {item.spanId === spanId && <Tag color="green">this call</Tag>}
              {item.redacted && <Tag>redacted</Tag>}
            </div>
            {FIELD_ORDER.filter((field) => item.fields[field]).map((field) => (
              <div key={field}>
                <div className="mb-1 text-[11px] font-semibold tracking-wide text-gray-500 uppercase dark:text-gray-400">
                  {FIELD_LABELS[field]}
                </div>
                <pre className="m-0 max-h-80 overflow-auto rounded bg-gray-50 p-2 text-xs break-words whitespace-pre-wrap text-gray-800 dark:bg-gray-800 dark:text-gray-100">
                  {display(item.fields[field] ?? '')}
                </pre>
              </div>
            ))}
          </section>
        ))}
      </div>
    </Drawer>
  );
};
