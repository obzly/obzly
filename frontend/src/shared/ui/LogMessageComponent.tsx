import { CopyOutlined } from '@ant-design/icons';
import { App, Button } from 'antd';
import { type JSX, useMemo } from 'react';

import { copyToClipboard } from '../lib';
import { formatLogMessage } from '../lib/formatLogMessage';
import { CodeHighlighter } from './CodeHighlighter';

interface Props {
  message: string;
  /** Tailwind max-height class of the message block. */
  maxHeightClass?: string;
}

/**
 * A log's whole message: a JSON object or array indented and highlighted
 * (ingest may store it on one line), anything else as stored. Copy copies
 * what is shown; Copy raw the message as stored.
 */
export const LogMessageComponent = ({
  message,
  maxHeightClass = 'max-h-48',
}: Props): JSX.Element => {
  const { message: feedback } = App.useApp();
  const formatted = useMemo(() => formatLogMessage(message), [message]);

  const copy = async (text: string, label: string) => {
    if (await copyToClipboard(text)) feedback.success(`${label} copied`);
    else feedback.error(`Could not copy the ${label.toLowerCase()}`);
  };

  return (
    <div className="flex min-w-0 flex-col gap-1">
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs font-medium text-gray-500 dark:text-gray-400">
          Message{formatted.isJson && ' (JSON, indented)'}
        </span>
        <span className="flex gap-1">
          <Button
            size="small"
            icon={<CopyOutlined />}
            onClick={() => copy(formatted.text, 'Message')}
          >
            Copy
          </Button>
          {formatted.isJson && (
            <Button
              size="small"
              title="Copy the message as stored, without the indentation"
              onClick={() => copy(message, 'Raw message')}
            >
              Copy raw
            </Button>
          )}
        </span>
      </div>
      {formatted.isJson ? (
        <div
          className={`overflow-auto rounded-xl border border-gray-200 dark:border-gray-700 ${maxHeightClass}`}
          data-testid="log-message-json"
        >
          <CodeHighlighter
            language="json"
            customStyle={{ margin: 0, fontSize: '12px', padding: '0.75rem', overflow: 'visible' }}
          >
            {formatted.text}
          </CodeHighlighter>
        </div>
      ) : (
        <div
          className={`overflow-auto rounded-xl bg-gray-50 p-3 font-mono text-xs leading-relaxed break-all whitespace-pre-wrap text-gray-800 dark:bg-gray-900/60 dark:text-gray-100 ${maxHeightClass}`}
        >
          {message}
        </div>
      )}
    </div>
  );
};
