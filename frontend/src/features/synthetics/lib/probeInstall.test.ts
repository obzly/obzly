import { describe, expect, it } from 'vitest';

import type { ProbeBrowser, ProbeMember } from '../../../entity/synthetics';
import { browserState, installChecks, installSnippet } from './probeInstall';

const options = {
  controlPlane: 'https://obzly.example.com',
  token: 'obz_prb_1',
  version: '1.3.1',
  browser: true,
  browserPath: '/usr/bin/chromium',
};

const member = (name: string, browsers: ProbeBrowser[] = [], live = true): ProbeMember => ({
  name,
  version: '1.3.1',
  checks: 0,
  firstSeen: '2026-12-13T10:00:00Z',
  lastSeenAt: '2026-12-13T10:00:00Z',
  live,
  browser: browsers.some((browser) => browser.version && !browser.problem),
  browsers,
});

const works: ProbeBrowser = { name: 'chromium', version: 'Chrome/160.0.8195.19' };
const unreachable: ProbeBrowser = { name: 'chromium', problem: 'unreachable' };
const starting: ProbeBrowser = { name: 'chromium', problem: 'starting' };

describe('installSnippet', () => {
  it('runs the Compose file of this release for Docker with a browser', () => {
    const snippet = installSnippet('docker', options);
    expect(snippet).toContain('/releases/download/v1.3.1/compose.browser.yaml');
    expect(snippet).toContain('/releases/download/v1.3.1/seccomp-browser.json');
    expect(snippet).toContain('OBZLY_PROBE_TOKEN=obz_prb_1\nEOF\n');
    expect(snippet).not.toContain('docker run');
  });

  it('runs one container for Docker without a browser', () => {
    const snippet = installSnippet('docker', { ...options, browser: false });
    expect(snippet).toContain('ghcr.io/obzly/obzly-probe:v1.3.1');
    expect(snippet).not.toContain('compose');
  });

  it('installs the latest release from a development build', () => {
    expect(installSnippet('linux', { ...options, version: '' })).toContain(
      '/releases/latest/download/install.sh',
    );
  });

  it('quotes a browser path with spaces', () => {
    expect(
      installSnippet('linux', { ...options, browserPath: "/opt/Fabrikam's Browser/chrome" }),
    ).toContain(`OBZLY_PROBE_CHROMIUM_PATH='/opt/Fabrikam'\\''s Browser/chrome' \\\n`);
    expect(installSnippet('linux', { ...options, browser: false })).not.toContain('CHROMIUM');
  });

  it('turns the browser on in the chart only when chosen', () => {
    const flag = '--set browsers.chromium.enabled=true';
    expect(installSnippet('helm', options)).toContain(flag);
    expect(installSnippet('helm', { ...options, browser: false })).not.toContain(flag);
  });
});

describe('browserState', () => {
  it('names the versions that work, and says when an instance lacks one', () => {
    expect(browserState([member('a', [works]), member('b', [works])])).toEqual({
      state: 'works',
      title: 'Chromium 160',
      detail: undefined,
    });
    expect(browserState([member('a', [works]), member('b', [unreachable])]).detail).toContain(
      'Not on every instance',
    );
  });

  it('tells a problem from a start and from no browser', () => {
    expect(browserState([member('a', [unreachable])]).state).toBe('problem');
    expect(browserState([member('a', [starting])]).state).toBe('starting');
    expect(browserState([member('a')]).state).toBe('none');
  });

  it('accepts instances from a control plane that lists no browsers', () => {
    const old = { ...member('a'), browsers: undefined } as unknown as ProbeMember;
    expect(browserState([old]).state).toBe('none');
  });
});

describe('installChecks', () => {
  const states = (...args: Parameters<typeof installChecks>) =>
    installChecks(...args).map((check) => check.state);

  it('waits for a live instance, then tests its browser', () => {
    expect(states([], ['chromium'], false)).toEqual(['waiting', 'waiting']);
    expect(states([member('a', [works], false)], ['chromium'], false)).toEqual([
      'waiting',
      'waiting',
    ]);
    expect(states([member('a', [starting])], ['chromium'], false)).toEqual(['ok', 'waiting']);
    expect(states([member('a', [works])], ['chromium'], false)).toEqual(['ok', 'ok']);
    expect(states([member('a', [unreachable])], ['chromium'], false)).toEqual(['ok', 'problem']);
  });

  it('shows only the connection when no browser was chosen', () => {
    expect(states([member('a')], [], false)).toEqual(['ok']);
  });

  it('counts the instances whose browser works', () => {
    const [, check] = installChecks(
      [member('a', [works]), member('b', [unreachable])],
      ['chromium'],
      false,
    );
    expect(check).toMatchObject({ state: 'problem', title: 'Chromium works on 1 of 2 instances' });
  });

  it('says that instances on a replaced token are counted too', () => {
    expect(installChecks([member('a')], [], true)[0].detail).toContain('old token');
    expect(installChecks([member('a')], [], false)[0].detail).not.toContain('old token');
  });
});
