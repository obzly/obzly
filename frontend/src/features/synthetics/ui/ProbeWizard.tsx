import { CopyOutlined } from '@ant-design/icons';
import { Alert, App, Button, Checkbox, Input, Modal, Segmented } from 'antd';
import { useEffect, useState } from 'react';

import { APP_VERSION, getApplicationServer } from '../../../constants';
import {
  type ProbeMember,
  type ProbeTokenResponse,
  syntheticsApi,
} from '../../../entity/synthetics';
import { copyToClipboard } from '../../../shared/lib';
import {
  DEFAULT_BROWSER_PATH,
  type InstallCheck,
  type InstallKind,
  PROBE_BROWSERS,
  installChecks,
  installSnippet,
} from '../lib/probeInstall';

type Step = 'details' | 'browsers' | 'install' | 'check';

interface Props {
  /** The group whose token was just replaced: the wizard then starts at its new command. */
  replaced?: ProbeTokenResponse;
  onChanged: () => void;
  onClose: () => void;
}

const STEPS: { key: Step; label: string }[] = [
  { key: 'details', label: 'Details' },
  { key: 'browsers', label: 'Browsers' },
  { key: 'install', label: 'Install' },
  { key: 'check', label: 'Check' },
];

const POLL_MS = 5_000;

const SANDBOX_DOCS = 'https://github.com/obzly/obzly/blob/main/docs/SYNTHETICS.md#the-sandbox';

const releaseVersion = () => (APP_VERSION && /^\d/.test(APP_VERSION) ? APP_VERSION : '');

/** Adds a probe group: its location, its browsers, the command to run, and whether that worked. */
export const ProbeWizard = ({ replaced, onChanged, onClose }: Props) => {
  const { message } = App.useApp();
  const [step, setStep] = useState<Step>(replaced ? 'install' : 'details');
  const [form, setForm] = useState({ name: '', location: '', description: '' });
  const [created, setCreated] = useState(replaced);
  // A replaced token keeps the browsers the group has, working or not.
  const [browsers, setBrowsers] = useState<string[]>(() =>
    PROBE_BROWSERS.map((browser) => browser.name).filter(
      (name) =>
        !replaced ||
        (replaced.probe.members ?? []).some((member) =>
          (member.browsers ?? []).some((browser) => browser.name === name),
        ),
    ),
  );
  const [platform, setPlatform] = useState<InstallKind>('docker');
  const [browserPath, setBrowserPath] = useState(DEFAULT_BROWSER_PATH);
  const [saving, setSaving] = useState(false);
  const [members, setMembers] = useState<ProbeMember[]>([]);

  const create = async () => {
    setSaving(true);
    try {
      setCreated(await syntheticsApi.createProbe(form.name, form.location, form.description));
      setStep('install');
      onChanged();
    } catch (reason) {
      message.error((reason as Error).message);
    } finally {
      setSaving(false);
    }
  };

  const next = () => {
    switch (step) {
      case 'details':
        return setStep('browsers');
      case 'browsers':
        // The group exists once its command was shown; going back only changes the command.
        return created ? setStep('install') : void create();
      case 'install':
        return setStep('check');
      default:
        return close();
    }
  };

  const close = () => {
    onChanged();
    onClose();
  };

  const probeId = created?.probe.id;
  useEffect(() => {
    if (step !== 'check' || !probeId) return;
    let stopped = false;
    let timer: ReturnType<typeof setTimeout>;
    const poll = async () => {
      try {
        const probes = await syntheticsApi.listProbes();
        if (!stopped) setMembers(probes.find((probe) => probe.id === probeId)?.members ?? []);
      } catch {
        // The next poll tries again; the step keeps what it last saw.
      }
      if (!stopped) timer = setTimeout(poll, POLL_MS);
    };
    void poll();
    return () => {
      stopped = true;
      clearTimeout(timer);
    };
  }, [step, probeId]);

  const at = STEPS.findIndex(({ key }) => key === step);
  const hasBrowser = browsers.length > 0;
  const canBack = (step === 'browsers' && !created) || step === 'install' || step === 'check';
  const snippet = created
    ? installSnippet(platform, {
        controlPlane: getApplicationServer() || window.location.origin,
        token: created.token,
        version: releaseVersion(),
        browser: hasBrowser,
        browserPath,
      })
    : '';

  return (
    <Modal
      open
      width={800}
      title={created ? `Install ${created.probe.name}` : 'Add a probe group'}
      // The token is shown only here, so a stray click mustn't lose it.
      mask={{ closable: false }}
      onCancel={close}
      footer={
        <div className="flex items-center justify-between gap-3">
          <span>{canBack && <Button onClick={() => setStep(STEPS[at - 1].key)}>Back</Button>}</span>
          <Button
            type="primary"
            loading={saving}
            disabled={step === 'details' && (!form.name.trim() || !form.location.trim())}
            onClick={next}
          >
            {step === 'details' && 'Next'}
            {step === 'browsers' && (created ? 'Get the command' : 'Create and get the command')}
            {step === 'install' && 'I ran it'}
            {step === 'check' && 'Done'}
          </Button>
        </div>
      }
    >
      <div className="flex flex-col gap-5 pb-3">
        <ol className="m-0 grid list-none grid-cols-4 gap-3 p-0">
          {STEPS.map(({ key, label }, index) => (
            <li key={key} aria-current={index === at ? 'step' : undefined}>
              <div
                className={`h-[3px] rounded-sm ${index <= at ? 'bg-emerald-600' : 'bg-gray-200 dark:bg-gray-700'}`}
              />
              <div
                className={`mt-1.5 text-[13px] ${index === at ? 'font-semibold' : 'text-gray-500 dark:text-gray-400'}`}
              >
                {index + 1}. {label}
              </div>
            </li>
          ))}
        </ol>

        {step === 'details' && (
          <div className="flex flex-col gap-4">
            <label className="flex flex-col gap-1 text-xs font-medium">
              Name
              <Input
                autoFocus
                value={form.name}
                placeholder="aws-ap-south-1"
                onChange={(event) => setForm({ ...form, name: event.target.value })}
              />
            </label>
            <label className="flex flex-col gap-1 text-xs font-medium">
              Location
              <Input
                className="font-mono"
                value={form.location}
                placeholder="aws-ap-south-1"
                onChange={(event) =>
                  setForm({ ...form, location: event.target.value.toLowerCase() })
                }
              />
              <span className="font-normal text-gray-500 dark:text-gray-400">
                Monitors pick where they run by this label. One group per location.
              </span>
            </label>
            <label className="flex flex-col gap-1 text-xs font-medium">
              Description (optional)
              <Input
                value={form.description}
                onChange={(event) => setForm({ ...form, description: event.target.value })}
              />
            </label>
          </div>
        )}

        {step === 'browsers' && (
          <div className="flex flex-col gap-3.5">
            <p className="m-0 text-gray-500 dark:text-gray-400">
              Should this group run browser monitors? They load a page in a real browser, measure
              Web Vitals and keep screenshots, by default of runs that fail. Every other monitor
              type works without a browser.
            </p>
            {PROBE_BROWSERS.map(({ name, label, note }) => {
              const on = browsers.includes(name);
              return (
                <label
                  key={name}
                  className={`flex cursor-pointer items-start gap-3 rounded-xl border px-4 py-3.5 ${
                    on
                      ? 'border-emerald-600 bg-emerald-50 dark:bg-emerald-950/40'
                      : 'border-gray-200 dark:border-gray-700'
                  }`}
                >
                  <Checkbox
                    checked={on}
                    onChange={() =>
                      setBrowsers(
                        on ? browsers.filter((other) => other !== name) : [...browsers, name],
                      )
                    }
                  />
                  <span className="min-w-0 flex-1">
                    <span className="block text-[15px] font-semibold">{label}</span>
                    <span className="text-[13px] text-gray-500 dark:text-gray-400">{note}</span>
                  </span>
                  <span className="text-[13px] whitespace-nowrap text-gray-500 dark:text-gray-400">
                    + about 2 GB memory
                  </span>
                </label>
              );
            })}
            <p className="m-0 text-[13px] text-gray-500 dark:text-gray-400">
              {hasBrowser
                ? 'Each instance runs the browser beside the probe, in its own container. You can change this later by replacing the token and installing again.'
                : "No browser: browser monitors won't run at this location. You can add one later by replacing the token and installing again."}
            </p>
          </div>
        )}

        {step === 'install' && (
          <div className="flex flex-col items-start gap-3.5">
            <Alert
              type="warning"
              showIcon
              className="w-full"
              title="Copy the command now: its token is shown only once."
            />
            <Segmented<InstallKind>
              value={platform}
              onChange={setPlatform}
              options={[
                { value: 'linux', label: 'Linux server' },
                { value: 'docker', label: 'Docker' },
                { value: 'helm', label: 'Kubernetes (Helm)' },
              ]}
            />
            {platform === 'linux' && hasBrowser && (
              <label className="flex w-full flex-col gap-1 text-xs font-medium">
                Path to Chromium, Chrome or Edge on the server
                <Input
                  className="font-mono"
                  value={browserPath}
                  placeholder={DEFAULT_BROWSER_PATH}
                  onChange={(event) => setBrowserPath(event.target.value)}
                />
                <span className="font-normal text-gray-500 dark:text-gray-400">
                  Install the browser first. The probe starts it from here.
                </span>
              </label>
            )}
            <div className="relative w-full">
              <pre className="m-0 max-h-[300px] overflow-auto rounded-xl bg-gray-50 p-3 pr-24 font-mono text-xs leading-relaxed dark:bg-gray-900">
                {snippet}
              </pre>
              <Button
                size="small"
                className="absolute! top-2.5 right-2.5"
                icon={<CopyOutlined />}
                onClick={() => copyToClipboard(snippet).then(() => message.success('Copied'))}
              >
                Copy
              </Button>
            </div>
            <p className="m-0 text-[13px] text-gray-500 dark:text-gray-400">
              {platform === 'helm'
                ? 'Three replicas by default, spread over zones and nodes; change replicas for more or fewer.'
                : 'Run the same command on more machines to add instances to the group; each names itself after its host.'}
              {platform === 'linux' &&
                ' The installer checks the release signature with cosign, so install cosign on the server first.'}
            </p>
            {platform === 'helm' && hasBrowser && (
              <details className="w-full rounded-xl border border-gray-200 px-3.5 py-2.5 dark:border-gray-700">
                <summary className="cursor-pointer font-medium">
                  My namespace enforces strict pod security
                </summary>
                <p className="mt-2 mb-0 text-[13px] text-gray-500 dark:text-gray-400">
                  The browser&apos;s sandbox needs a looser seccomp profile than such namespaces
                  allow. Either install <code>seccomp-browser.json</code> on the nodes and select it
                  in the chart, or turn the sandbox off and monitor only pages you trust.{' '}
                  <a href={SANDBOX_DOCS} target="_blank" rel="noreferrer">
                    How to do both
                  </a>
                </p>
              </details>
            )}
          </div>
        )}

        {step === 'check' && (
          <div className="flex flex-col gap-3.5">
            <p className="m-0 text-gray-500 dark:text-gray-400">
              Run the command, then watch it connect here. You can close this window; the same
              details stay in the probe list.
            </p>
            <ul
              aria-live="polite"
              className="m-0 list-none divide-y divide-gray-200 rounded-xl border border-gray-200 p-0 dark:divide-gray-700 dark:border-gray-700"
            >
              {installChecks(members, browsers, !!replaced).map((check, index) => (
                <li key={index} className="flex gap-3 px-4 py-3.5">
                  <CheckDot state={check.state} />
                  <span className="min-w-0">
                    <span className="block font-semibold">{check.title}</span>
                    <span className="text-[13px] text-gray-500 dark:text-gray-400">
                      {check.detail}
                    </span>
                  </span>
                </li>
              ))}
            </ul>
          </div>
        )}
      </div>
    </Modal>
  );
};

const CHECK_DOT: Record<InstallCheck['state'], { label: string; className: string }> = {
  ok: { label: 'Works', className: 'border-emerald-600 bg-emerald-600' },
  problem: { label: 'Problem', className: 'border-red-600 bg-red-600' },
  waiting: { label: 'Waiting', className: 'animate-pulse border-gray-400' },
};

const CheckDot = ({ state }: { state: InstallCheck['state'] }) => (
  <span
    role="img"
    aria-label={CHECK_DOT[state].label}
    className={`mt-1.5 h-3 w-3 shrink-0 rounded-full border-2 ${CHECK_DOT[state].className}`}
  />
);
