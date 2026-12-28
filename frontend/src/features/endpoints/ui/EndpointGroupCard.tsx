import { CopyOutlined } from '@ant-design/icons';
import { App, Button, Tooltip } from 'antd';
import type { JSX, ReactNode } from 'react';

import { copyToClipboard } from '../../../shared/lib';
import { Card } from '../../../shared/ui/v2';
import type { EndpointGroup } from '../lib/endpoints';

interface Props {
  group: EndpointGroup;
  /** Shown but not copied: the address in them is still the placeholder. */
  incomplete?: boolean;
  extra?: ReactNode;
}

/** One kind of address: what it needs, then each address with a copy button. */
export const EndpointGroupCard = ({ group, incomplete, extra }: Props): JSX.Element => {
  const { message } = App.useApp();

  const copy = async (value: string) => {
    if (await copyToClipboard(value)) message.success('Copied');
    else message.error("Couldn't copy. Select the text and copy it yourself.");
  };

  return (
    <Card title={group.title} subtitle={group.auth} extra={extra} bodyClassName="flex flex-col">
      {group.off ? (
        <p className="m-0 text-[13px] text-gray-500 dark:text-gray-400">{group.off}</p>
      ) : (
        group.endpoints.map(({ label, value, note }) => (
          <div
            key={label}
            className="flex flex-wrap items-start gap-x-4 gap-y-1 border-t border-gray-100 py-2.5 first:border-t-0 first:pt-0 last:pb-0 dark:border-gray-700"
          >
            <div className="flex-[1_1_180px] text-[13px] font-medium text-gray-700 lg:max-w-[230px] dark:text-gray-200">
              {label}
            </div>
            <div className="min-w-0 flex-[999_1_320px]">
              <div className="flex items-start gap-2">
                <code
                  className={`min-w-0 flex-1 font-mono text-[12.5px] leading-6 [overflow-wrap:anywhere] ${
                    incomplete
                      ? 'text-gray-400 dark:text-gray-500'
                      : 'text-gray-900 dark:text-gray-50'
                  }`}
                >
                  {value}
                </code>
                <Tooltip title={incomplete ? "Enter the Site's address first" : undefined}>
                  <Button
                    size="small"
                    type="text"
                    disabled={incomplete}
                    icon={<CopyOutlined />}
                    aria-label={`Copy ${label}`}
                    onClick={() => void copy(value)}
                  />
                </Tooltip>
              </div>
              {note && <div className="text-xs text-gray-500 dark:text-gray-400">{note}</div>}
            </div>
          </div>
        ))
      )}
    </Card>
  );
};
