import { Alert, App, Button, Input, InputNumber, Switch, Tooltip } from 'antd';
import { type JSX, type ReactNode, useId, useState } from 'react';

import { type RumApp, type RumAppRequest, rumApi } from '../../../entity/rum';
import { useUnsavedChanges } from '../../../shared/lib';
import { Card } from '../../../shared/ui/v2';
import {
  type AppDraft,
  MAX_DAILY_LIMIT,
  MAX_NAME_LENGTH,
  MIN_DAILY_LIMIT,
  NEW_APP,
  draftOf,
  draftProblems,
  isDirty,
  requestOf,
} from '../lib/appForm';
import { counted } from '../lib/format';
import { isLimitReached } from '../lib/status';

interface Props {
  projectId: string;
  /** Absent while adding a web app. */
  app?: RumApp;
  canManage: boolean;
  onSaved: (app: RumApp) => void;
  onDeleted: () => void;
  onCancel: () => void;
}

const ADMINS_ONLY = 'Only project admins can change these settings';

/** Label and help on the left, the control on the right, problems underneath. */
const Row = ({
  label,
  help,
  problems,
  control,
}: {
  label: string;
  help: ReactNode;
  problems?: string[];
  control: (ids: { labelId: string; helpId: string }) => ReactNode;
}): JSX.Element => {
  const labelId = useId();
  const helpId = useId();
  return (
    <div className="flex flex-wrap items-center justify-between gap-x-6 gap-y-2 border-b border-gray-200 py-3 last:border-b-0 dark:border-gray-700">
      <div className="min-w-0 flex-[1_1_240px]">
        <div id={labelId} className="text-sm font-medium text-gray-900 dark:text-gray-50">
          {label}
        </div>
        <div id={helpId} className="text-xs text-gray-500 dark:text-gray-400">
          {help}
        </div>
      </div>
      <div className="max-w-full">{control({ labelId, helpId })}</div>
      {problems && (
        <ul
          role="alert"
          className="m-0 w-full list-none p-0 text-xs [overflow-wrap:anywhere] text-[var(--v2-red)]"
        >
          {problems.map((problem) => (
            <li key={problem}>{problem}</li>
          ))}
        </ul>
      )}
    </div>
  );
};

/** What the dialog says before the rate limits go off. */
export const LimitsOffText = (): JSX.Element => (
  <>
    <p className="mt-0">
      This removes the limits per second, per day and per visitor address. Anyone who copies the key
      can then send far more, and it all uses your storage.
    </p>
    <ul className="my-2 list-disc pl-5">
      <li>
        Obzly still keeps a safety ceiling of 10,000 events a second per Site. All web apps without
        rate limits share it, and one web app can use at most 80% of it.
      </li>
      <li>Heavy traffic makes log search in this project slower.</li>
      <li>The daily limit no longer applies, so nothing stops a flood for the rest of the day.</li>
    </ul>
    <p className="mb-0">The change is recorded in the audit log.</p>
  </>
);

/** One web app's settings: what it accepts and sends on the left, privacy on the right. */
export const WebAppForm = ({
  projectId,
  app,
  canManage,
  onSaved,
  onDeleted,
  onCancel,
}: Props): JSX.Element => {
  const { message, modal } = App.useApp();
  const [saved, setSaved] = useState<AppDraft>(() => (app ? draftOf(app) : NEW_APP));
  const [draft, setDraft] = useState<AppDraft>(saved);
  // A new form isn't wrong before the first try to save it.
  const [showProblems, setShowProblems] = useState(!!app);
  const [isSaving, setIsSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const set = (patch: Partial<AppDraft>) => setDraft((current) => ({ ...current, ...patch }));
  const allProblems = draftProblems(draft);
  const hasProblems = Object.keys(allProblems).length > 0;
  const problems = showProblems ? allProblems : {};
  const dirty = isDirty(draft, saved);
  useUnsavedChanges(dirty);
  const disabled = !canManage || isSaving;
  // Events also count while the limits are off, so turning them on can stop collection at once.
  const isOverToday = !!app && isLimitReached({ ...app, ...draft });

  const store = async (request: RumAppRequest, done: string): Promise<RumApp | null> => {
    setIsSaving(true);
    setError(null);
    try {
      const result = app
        ? await rumApi.updateApp(projectId, app.id, request)
        : await rumApi.createApp(projectId, request);
      message.success(done);
      onSaved(result);
      return result;
    } catch (e) {
      setError((e as Error).message);
      return null;
    } finally {
      setIsSaving(false);
    }
  };

  const save = async () => {
    setShowProblems(true);
    if (hasProblems) return;
    const result = await store(
      requestOf(draft, app?.enabled ?? true),
      app ? 'Saved. Visitors get it within a few minutes.' : 'Web app added',
    );
    if (!result) return;
    setSaved(draftOf(result));
    setDraft(draftOf(result));
  };

  const setRateLimits = (on: boolean) => {
    if (on) {
      set({ rateLimitsEnabled: true });
      return;
    }
    modal.confirm({
      title: 'Turn off rate limits?',
      content: <LimitsOffText />,
      okText: 'Turn off limits',
      okButtonProps: { danger: true },
      autoFocusButton: 'cancel',
      cancelText: 'Keep limits',
      onOk: () => set({ rateLimitsEnabled: false }),
    });
  };

  // Turning on or off keeps the stored settings: edits in the form are saved on their own.
  const setEnabled = (enabled: boolean) => {
    if (!app) return;
    const apply = () =>
      store(requestOf(draftOf(app), enabled), enabled ? 'Turned on' : 'Turned off').then(
        () => undefined,
      );
    if (enabled) {
      void apply();
      return;
    }
    modal.confirm({
      title: `Turn off "${app.name}"?`,
      content:
        'Nothing is collected while it is off, and visits in that time are not filled in later. You keep what was already collected.',
      okText: 'Turn off',
      onOk: apply,
    });
  };

  const remove = () => {
    if (!app) return;
    modal.confirm({
      title: `Delete "${app.name}"?`,
      content:
        'Its visits, errors and sessions can no longer be opened, and its key stops working. This cannot be undone. Remove the script from your site too.',
      okText: 'Delete web app',
      okButtonProps: { danger: true },
      autoFocusButton: 'cancel',
      onOk: async () => {
        try {
          await rumApi.deleteApp(projectId, app.id);
          message.success('Web app deleted');
          onDeleted();
        } catch (e) {
          message.error((e as Error).message);
        }
      },
    });
  };

  const toggle = (
    key: 'traceEnabled' | 'waitForConsent' | 'rememberSession' | 'countryEnabled',
    label: string,
    help: ReactNode,
  ) => (
    <Row
      label={label}
      help={help}
      control={({ labelId, helpId }) => (
        <Switch
          aria-labelledby={labelId}
          aria-describedby={helpId}
          checked={draft[key]}
          disabled={disabled}
          onChange={(on) => set({ [key]: on })}
        />
      )}
    />
  );

  return (
    <div className="flex flex-col gap-4">
      <div className="grid grid-cols-[repeat(auto-fit,minmax(min(100%,420px),1fr))] items-start gap-4">
        <Card title={app?.name ?? 'New web app'}>
          <Row
            label="Name"
            help="How it is listed here"
            problems={problems.name}
            control={({ labelId, helpId }) => (
              <Input
                aria-labelledby={labelId}
                aria-describedby={helpId}
                className="!w-[min(400px,100%)]"
                style={{ minWidth: 220 }}
                value={draft.name}
                disabled={disabled}
                maxLength={MAX_NAME_LENGTH}
                placeholder="contoso-shop"
                status={problems.name && 'error'}
                onChange={(e) => set({ name: e.target.value })}
              />
            )}
          />
          <Row
            label="Allowed sites"
            help="Separate several sites with commas. Data from any other site is refused."
            problems={problems.sites}
            control={({ labelId, helpId }) => (
              <Input
                aria-labelledby={labelId}
                aria-describedby={helpId}
                aria-invalid={!!problems.sites}
                className="!w-[400px] max-w-full"
                value={draft.sites}
                disabled={disabled}
                placeholder="https://shop.example.com, https://www.example.com"
                status={problems.sites && 'error'}
                onChange={(e) => set({ sites: e.target.value })}
                onBlur={() => draft.sites && setShowProblems(true)}
              />
            )}
          />
          <Row
            label="Sessions to keep"
            help="Lower it for busy sites. Kept sessions are complete."
            problems={problems.sampleRate}
            control={({ labelId, helpId }) => (
              <InputNumber<number>
                aria-labelledby={labelId}
                aria-describedby={helpId}
                className="!w-[110px]"
                min={1}
                max={100}
                precision={0}
                suffix="%"
                value={draft.sampleRate}
                disabled={disabled}
                onChange={(value) => value !== null && set({ sampleRate: value })}
              />
            )}
          />
          <Row
            label="Rate limits"
            help="On: 100 events a second and the daily limit below. Off: anyone who copies the key can send far more."
            control={({ labelId, helpId }) => (
              <Switch
                aria-labelledby={labelId}
                aria-describedby={helpId}
                checked={draft.rateLimitsEnabled}
                disabled={disabled}
                onChange={setRateLimits}
              />
            )}
          />
          <Row
            label="Daily limit"
            help={
              <>
                Events per day (UTC), at 2 KB of stored data each on average. Collection stops for
                the day at either limit.
                <span role="status" className="block text-amber-700 dark:text-amber-400">
                  {isOverToday &&
                    `${counted(app.eventsToday, 'event')}${app.eventsToday < draft.dailyLimit ? ', larger than 2 KB on average,' : ''} arrived today already, so with this limit nothing is collected until 00:00 UTC.`}
                </span>
              </>
            }
            problems={problems.dailyLimit}
            control={({ labelId, helpId }) => (
              <InputNumber<number>
                aria-labelledby={labelId}
                aria-describedby={helpId}
                className="!w-[150px]"
                min={MIN_DAILY_LIMIT}
                max={MAX_DAILY_LIMIT}
                precision={0}
                value={draft.dailyLimit}
                disabled={disabled || !draft.rateLimitsEnabled}
                formatter={(value) => `${value ?? ''}`.replace(/\B(?=(\d{3})+(?!\d))/g, ',')}
                parser={(text) => Number((text ?? '').replace(/[^\d]/g, ''))}
                onChange={(value) => value !== null && set({ dailyLimit: value })}
              />
            )}
          />
          {toggle(
            'traceEnabled',
            'Link requests to backend traces',
            <>
              Adds a trace header to requests to your own site.{' '}
              <span className="text-amber-700 dark:text-amber-400">
                A request that redirects to another website can then fail, so test your site first.
              </span>
            </>,
          )}
          {draft.traceEnabled && (
            <Row
              label="Also link requests to"
              help="Optional. Other addresses your pages call, separated by commas. Write each in full: * doesn't work here. Each must accept the traceparent header (CORS), or its requests fail."
              problems={problems.traceSites}
              control={({ labelId, helpId }) => (
                <Input
                  aria-labelledby={labelId}
                  aria-describedby={helpId}
                  className="!w-[400px] max-w-full"
                  value={draft.traceSites}
                  disabled={disabled}
                  placeholder="https://api.example.com"
                  status={problems.traceSites && 'error'}
                  onChange={(e) => set({ traceSites: e.target.value })}
                  onBlur={() => draft.traceSites && setShowProblems(true)}
                />
              )}
            />
          )}
        </Card>

        <Card title="Privacy">
          {toggle(
            'waitForConsent',
            'Wait for consent',
            <>
              Nothing is collected until your page calls <code>window.obzlyRum?.start()</code>. The
              notes under the script say when.
            </>,
          )}
          {toggle(
            'rememberSession',
            'Remember the session in the tab',
            'Off: each page load counts as its own session',
          )}
          {toggle(
            'countryEnabled',
            'Show countries',
            'Looked up on arrival. The IP address is not stored.',
          )}
          <p className="m-0 mt-3 text-[13px] text-gray-500 dark:text-gray-400">
            Always on: everything after ? in an address is removed, and ids and emails in addresses
            are masked. Typed text, clicks and screen recordings are never collected.
          </p>
        </Card>
      </div>

      {error && <Alert type="error" showIcon title="Couldn't save" description={error} />}

      <div className="flex flex-wrap items-center gap-2">
        <Tooltip title={canManage ? undefined : ADMINS_ONLY}>
          <Button
            type="primary"
            loading={isSaving}
            disabled={!canManage || (showProblems && hasProblems) || (!!app && !dirty)}
            onClick={() => void save()}
          >
            {app ? 'Save changes' : 'Add web app'}
          </Button>
        </Tooltip>
        {app ? (
          <>
            <Button disabled={disabled} onClick={() => setEnabled(!app.enabled)}>
              {app.enabled ? 'Turn off' : 'Turn on'}
            </Button>
            <Button danger disabled={disabled} onClick={remove}>
              Delete
            </Button>
          </>
        ) : (
          // Leaving a field can show problems and move this button from under the pointer.
          <Button onMouseDown={(e) => e.preventDefault()} onClick={onCancel}>
            Cancel
          </Button>
        )}
        {app && dirty && (
          <span className="text-xs text-gray-500 dark:text-gray-400">Unsaved changes</span>
        )}
        {!canManage && (
          <span className="text-xs text-gray-500 dark:text-gray-400">{ADMINS_ONLY}.</span>
        )}
      </div>
    </div>
  );
};
