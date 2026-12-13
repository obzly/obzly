import type { ProbeBrowser, ProbeMember } from '../../../entity/synthetics';

export type InstallKind = 'linux' | 'docker' | 'helm';

/** The browsers a probe can run, by the name it reports them under. */
export const PROBE_BROWSERS = [
  {
    name: 'chromium',
    label: 'Chromium',
    note: 'The engine behind Chrome and Edge. Measures every Web Vital Obzly shows.',
  },
];

export interface InstallOptions {
  controlPlane: string;
  token: string;
  /** Without a v; empty for a development build, which installs the latest release. */
  version: string;
  browser: boolean;
  /** Linux only: the browser installed on the server. */
  browserPath: string;
}

export const DEFAULT_BROWSER_PATH = '/usr/bin/chromium';

const shellQuote = (value: string): string =>
  /^[\w@%+=:,./-]+$/.test(value) ? value : `'${value.replace(/'/g, `'\\''`)}'`;

export const installSnippet = (kind: InstallKind, options: InstallOptions): string => {
  const { controlPlane, token, version, browser } = options;
  const files = `https://github.com/obzly/obzly/releases/${version ? `download/v${version}` : 'latest/download'}`;
  switch (kind) {
    case 'linux':
      return [
        `curl -fsSL ${files}/install.sh | \\`,
        `  sudo OBZLY_CONTROL_PLANE_URL=${controlPlane} \\`,
        ...(browser
          ? [
              `    OBZLY_PROBE_CHROMIUM_PATH=${shellQuote(options.browserPath.trim() || DEFAULT_BROWSER_PATH)} \\`,
            ]
          : []),
        `    OBZLY_PROBE_TOKEN=${token} sh`,
      ].join('\n');
    case 'docker':
      if (browser) {
        return [
          'mkdir -p obzly-probe && cd obzly-probe',
          `curl -fsSLO ${files}/seccomp-browser.json`,
          `curl -fsSLO ${files}/compose.browser.yaml`,
          "(umask 077 && cat > .env) <<'EOF'",
          `OBZLY_CONTROL_PLANE_URL=${controlPlane}`,
          `OBZLY_PROBE_TOKEN=${token}`,
          'EOF',
          'docker compose -f compose.browser.yaml up -d',
        ].join('\n');
      }
      return [
        'docker run -d --name obzly-probe --restart unless-stopped \\',
        `  -e OBZLY_CONTROL_PLANE_URL=${controlPlane} \\`,
        `  -e OBZLY_PROBE_TOKEN=${token} \\`,
        '  -v obzly-probe:/var/lib/obzly-probe \\',
        `  ghcr.io/obzly/obzly-probe:${version ? `v${version}` : 'latest'}`,
      ].join('\n');
    default:
      return [
        'helm upgrade --install obzly-probe deploy/helm/obzly-probe \\',
        '  --namespace obzly-probe --create-namespace \\',
        `  --set controlPlaneUrl=${controlPlane} \\`,
        `  --set token=${token} \\`,
        ...(browser ? ['  --set browsers.chromium.enabled=true \\'] : []),
        '  --set replicas=3',
      ].join('\n');
  }
};

export const browserLabel = (name: string): string =>
  PROBE_BROWSERS.find((browser) => browser.name === name)?.label ?? name;

/** "Chromium 160", from the "Chrome/160.0.8195.19" a browser reports. */
export const browserVersion = ({ name, version }: ProbeBrowser): string => {
  const major = version?.match(/\/(\d+)/)?.[1];
  return major ? `${browserLabel(name)} ${major}` : browserLabel(name);
};

const PROBLEM: Record<NonNullable<ProbeBrowser['problem']>, string> = {
  starting: 'It is being tested; this takes up to a minute.',
  unreachable:
    "The probe can't reach it. The browser container's log says why; usually its sandbox needs seccomp-browser.json.",
  sandbox:
    'It runs without its sandbox, or the sandbox is not allowed to start here. The sandbox needs unprivileged user namespaces.',
  options:
    "It was started without options that keep pages inside the probe's network rules. The probe's log names them.",
  failed: "It didn't load a test page. The probe's log says why.",
};

export const browserProblem = ({ problem }: ProbeBrowser): string | undefined =>
  problem && (PROBLEM[problem] ?? PROBLEM.failed);

export interface BrowserState {
  state: 'works' | 'starting' | 'problem' | 'none';
  /** What to call it: versions when it works. */
  title: string;
  detail?: string;
}

const isWorking = (browser: ProbeBrowser) => !!browser.version && !browser.problem;

/** One line for the browsers of a group's live instances, or of one instance. */
export const browserState = (members: ProbeMember[]): BrowserState => {
  const browsers = members.flatMap((member) => member.browsers ?? []);
  const working = browsers.filter(isWorking);
  const broken = browsers.find((browser) => browser.problem && browser.problem !== 'starting');
  if (working.length > 0) {
    return {
      state: 'works',
      title: [...new Set(working.map(browserVersion))].sort().join(', '),
      detail: broken && `Not on every instance. ${browserProblem(broken)}`,
    };
  }
  if (broken) {
    return {
      state: 'problem',
      title: `${browserLabel(broken.name)} doesn't work`,
      detail: browserProblem(broken),
    };
  }
  const starting = browsers.find((browser) => browser.problem === 'starting');
  if (starting) {
    return {
      state: 'starting',
      title: `${browserLabel(starting.name)} is starting`,
      detail: PROBLEM.starting,
    };
  }
  return { state: 'none', title: 'No' };
};

export interface InstallCheck {
  state: 'ok' | 'waiting' | 'problem';
  title: string;
  detail: string;
}

/**
 * What the last step of the wizard shows. replaced: the group got a new token, so instances still on
 * the old one are live too, and nothing tells them apart.
 */
export const installChecks = (
  members: ProbeMember[],
  browsers: string[],
  replaced: boolean,
): InstallCheck[] => {
  const live = members.filter((member) => member.live);
  if (live.length === 0) {
    return [
      {
        state: 'waiting',
        title: 'Waiting for the first instance',
        detail: 'It usually connects within a minute of starting',
      },
      ...browsers.map((name) => ({
        state: 'waiting' as const,
        title: browserLabel(name),
        detail: 'Tested once the probe connects',
      })),
    ];
  }

  const names = live
    .slice(0, 3)
    .map((member) => (member.version ? `${member.name} (${member.version})` : member.name))
    .join(', ');
  const more = live.length > 3 ? ` and ${live.length - 3} more` : '';
  return [
    {
      state: 'ok',
      title: live.length === 1 ? 'Probe connected' : `${live.length} instances connected`,
      detail:
        names + more + (replaced ? '. Instances still on the old token are counted here too.' : ''),
    },
    ...browsers.map((name): InstallCheck => {
      const label = browserLabel(name);
      const found = live.flatMap((member) =>
        (member.browsers ?? []).filter((browser) => browser.name === name),
      );
      const working = found.filter(isWorking);
      const broken = found.find((browser) => browser.problem && browser.problem !== 'starting');
      if (broken) {
        return {
          state: 'problem',
          title:
            working.length > 0
              ? `${label} works on ${working.length} of ${live.length} instances`
              : `${label} doesn't work yet`,
          detail: `${browserProblem(broken)} The probe tests it again every minute; other monitors run as normal.`,
        };
      }
      if (working.length > 0) {
        return {
          state: 'ok',
          title:
            working.length === live.length
              ? `${label} works`
              : `${label} works on ${working.length} of ${live.length} instances`,
          detail: `${[...new Set(working.map(browserVersion))].sort().join(', ')}. Page traffic stays inside the probe's network rules`,
        };
      }
      if (found.length > 0) {
        return { state: 'waiting', title: label, detail: PROBLEM.starting };
      }
      return {
        state: 'waiting',
        title: label,
        detail:
          'No live instance was started with it. Was it installed with the command shown here?',
      };
    }),
  ];
};
