import { Alert, Button } from 'antd';
import type { JSX, ReactNode } from 'react';

import type { RumApp } from '../../../entity/rum';
import { Card } from '../../../shared/ui/v2';
import type { SnippetTarget } from '../lib/snippet';
import { InstallSnippet } from './InstallSnippet';

const Step = ({ n, title, children }: { n: number; title: string; children: ReactNode }) => (
  <li className="flex gap-3 border-t border-gray-200 pt-4 dark:border-gray-700">
    <span className="flex h-7 w-7 shrink-0 items-center justify-center rounded-full bg-[var(--v2-ok-soft)] text-[13px] font-semibold text-[var(--v2-accent)]">
      {n}
    </span>
    <div className="min-w-0 flex-1">
      <div className="text-sm font-semibold text-gray-900 dark:text-gray-50">{title}</div>
      <div className="mt-1 text-[13px] text-gray-600 dark:text-gray-300">{children}</div>
    </div>
  </li>
);

/** Shown on every data tab until the project has a web app. */
export const Onboarding = ({
  canManage,
  onAdd,
}: {
  canManage: boolean;
  onAdd: () => void;
}): JSX.Element => (
  <div className="max-w-4xl">
    <Card title="See how your site works for real visitors">
      <p className="m-0 text-sm text-gray-600 dark:text-gray-300">
        A small script on your pages reports how fast they load, which errors visitors hit, and
        which requests are slow or fail. Requests can also be linked to their backend traces. It
        sets no cookies and doesn&apos;t collect names, emails, typed text or IP addresses.
      </p>
      <ol className="mt-4 mb-0 flex list-none flex-col gap-4 p-0">
        <Step n={1} title="Add a web app">
          Name it and list the sites it runs on. Data from any other site is refused.
          <div className="mt-2">
            {canManage ? (
              <Button type="primary" onClick={onAdd}>
                Add web app
              </Button>
            ) : (
              'Only project admins can add one, so ask one of them.'
            )}
          </div>
        </Step>
        <Step n={2} title="Add the script to your site">
          Obzly shows you one script tag. Put it first in <code>&lt;head&gt;</code>.
        </Step>
        <Step n={3} title="Open your site">
          Your own visit appears here within a minute or two.
        </Step>
      </ol>
    </Card>
  </div>
);

/** Shown on the Overview while nothing has arrived from a web app lately. */
export const WaitingForData = ({
  app,
  target,
}: {
  app: RumApp;
  target: SnippetTarget;
}): JSX.Element => (
  <div className="flex max-w-4xl flex-col gap-4">
    <Alert
      type="info"
      showIcon
      title={`No recent visits from "${app.name}"`}
      description={
        app.waitForConsent
          ? 'Add the script below if you haven’t yet, then open your site. This web app waits for consent, so no visitor data is sent until your page calls obzlyRum.start(); see below.'
          : 'Add the script below if you haven’t yet, then open your site. Your own visit appears here within a minute or two.'
      }
    />
    <InstallSnippet app={app} target={target} />
  </div>
);
