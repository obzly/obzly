import { describe, expect, it } from 'vitest';

import type { Probe, RunResult } from '../../../entity/synthetics';
import {
  formatVital,
  latestPictured,
  locationsWithoutBrowser,
  noPictureReason,
  rateVital,
  screenshotMode,
  screenshotOptions,
  vitalsOf,
} from './browser';

const probe = (location: string, browser: boolean): Probe => ({
  id: location,
  name: location,
  location,
  description: '',
  version: '1.3.1',
  lastSeenAt: null,
  createdAt: '2026-12-13T10:00:00Z',
  online: true,
  checks: 0,
  members: [],
  browser,
});

describe('locationsWithoutBrowser', () => {
  const probes = [probe('aws-eu-west-1', true), probe('office', false)];

  it('lists the chosen locations without a browser, unknown ones too', () => {
    expect(locationsWithoutBrowser(['aws-eu-west-1', 'office', 'gone'], probes)).toEqual([
      'office',
      'gone',
    ]);
  });

  it('is fine with every location while one has a browser', () => {
    expect(locationsWithoutBrowser([], probes)).toEqual([]);
    expect(locationsWithoutBrowser([], [probe('office', false)])).toEqual(['office']);
  });
});

describe('web vitals', () => {
  it('rates against the published limits', () => {
    expect(rateVital('lcp', 2500)).toBe('good');
    expect(rateVital('lcp', 2501)).toBe('needs improvement');
    expect(rateVital('ttfb', 1801)).toBe('poor');
    expect(rateVital('cls', 0.1)).toBe('good');
    expect(rateVital('cls', 0.3)).toBe('poor');
  });

  it('formats times and the unitless layout shift, zero included', () => {
    expect(formatVital('lcp', 1840)).toBe('1.84 s');
    expect(formatVital('cls', 0.04567)).toBe('0.046');
    expect(formatVital('cls', 0)).toBe('0');
    expect(formatVital('cls')).toBe('—');
    expect(vitalsOf({ lcpMs: 900, cls: 0 })).toEqual({
      lcp: 900,
      fcp: undefined,
      ttfb: undefined,
      cls: 0,
    });
  });
});

describe('screenshots', () => {
  const run = (browser: RunResult['browser']) => ({ browser }) as RunResult;

  it('takes one of failed runs unless the monitor says otherwise', () => {
    expect(screenshotMode(undefined)).toBe('failed');
    expect(screenshotMode({ screenshot: true })).toBe('failed');
    expect(screenshotMode({ screenshot: false, screenshotEveryRun: true })).toBe('never');
    for (const mode of ['failed', 'every', 'never'] as const) {
      expect(screenshotMode(screenshotOptions(mode))).toBe(mode);
    }
  });

  it('shows the newest stored one, passing over runs without', () => {
    const older = run({ screenshotId: 'b' });
    expect(latestPictured([run({}), run(undefined), older, run({ screenshotId: 'a' })])).toBe(
      older,
    );
    expect(latestPictured([run({})])).toBeUndefined();
  });

  it('says why there is none', () => {
    expect(noPictureReason(undefined, [run({})])).toContain('only when a run fails');
    expect(noPictureReason({ screenshot: false }, [])).toContain('takes no screenshots');
    expect(noPictureReason({ screenshotEveryRun: true }, [])).toContain('yet');
    const unopened = [{ status: 'down' } as RunResult];
    expect(noPictureReason(undefined, unopened)).toContain('page never opened');
    expect(noPictureReason({ screenshotEveryRun: true }, unopened)).toContain('page never opened');
    const refused = [run({ screenshotNote: "the Site didn't take the screenshot" })];
    expect(noPictureReason({ screenshotEveryRun: true }, refused)).toContain("didn't take");
  });
});
