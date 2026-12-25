import { CopyOutlined } from '@ant-design/icons';
import { App, Button } from 'antd';
import type { JSX } from 'react';

import type { RumApp } from '../../../entity/rum';
import { copyToClipboard } from '../../../shared/lib';
import { Card } from '../../../shared/ui/v2';
import { type SnippetTarget, installSnippet } from '../lib/snippet';

export const InstallSnippet = ({
  app,
  target,
}: {
  app: RumApp;
  target: SnippetTarget;
}): JSX.Element => {
  const { message } = App.useApp();
  const snippet = installSnippet(target, app.publicKey);
  const { address, siteId, isRumHost } = target;
  const host = address.replace(/^https?:\/\//, '');

  const copy = async () => {
    if (await copyToClipboard(snippet)) message.success('Copied');
    else message.error("Couldn't copy. Select the text and copy it yourself.");
  };

  return (
    <Card
      title="Add it to your site"
      extra={
        <Button icon={<CopyOutlined />} onClick={() => void copy()}>
          Copy
        </Button>
      }
      bodyClassName="flex flex-col gap-3"
    >
      <pre
        tabIndex={0}
        aria-label="Script to add"
        className="m-0 overflow-x-auto rounded-xl border border-gray-200 bg-[var(--v2-panel2)] p-3.5 font-mono text-[12.5px] leading-relaxed [overflow-wrap:anywhere] whitespace-pre-wrap text-gray-800 dark:border-gray-700 dark:text-gray-100"
      >
        {snippet}
      </pre>
      <div className="flex flex-col gap-2 text-[13px] text-gray-500 dark:text-gray-400">
        <p className="m-0">
          Put it first in <code>&lt;head&gt;</code>.{' '}
          {siteId &&
            'Visitors send to the control plane, which passes the data on to this Site, so the Site stays private. '}
          The key is public: it can only send visitor data for this web app, from its allowed sites.
          If your site sets a Content-Security-Policy, allow <code>{host}</code> in script-src and
          connect-src.
        </p>
        <p className="m-0">
          Visitors&apos; browsers must be able to reach{' '}
          <code className="[overflow-wrap:anywhere]">{address}/rum/v1/</code> and{' '}
          <code className="[overflow-wrap:anywhere]">
            {address}
            {siteId ? `/ingest/${siteId}` : ''}/v1/rum
          </code>
          .
          {!isRumHost &&
            ' If visitor data has its own host name, use that one in the script instead.'}
        </p>
        {app.waitForConsent && (
          <p className="m-0">
            This web app waits for consent. Call <code>window.obzlyRum?.start()</code> when a
            visitor agrees. On pages where they agreed before, add{' '}
            <code>onload=&quot;obzlyRum.start()&quot;</code> to the script tag instead: the script
            loads in the background, so a call from the page can come too early. A page that comes
            back with the Back button (<code>pageshow</code> with <code>persisted</code>) needs{' '}
            <code>start()</code> again. Call <code>window.obzlyRum?.stop()</code> when they withdraw
            it.
          </p>
        )}
        <p className="m-0">
          To compare releases, also add <code>data-release</code> with your own version, such as{' '}
          <code>data-release=&quot;2026.12.25&quot;</code>.
        </p>
      </div>
    </Card>
  );
};
