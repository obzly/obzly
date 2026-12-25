import { renderToString } from 'react-dom/server';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import type { RumApp, RumRange } from '../../../entity/rum';
import { visibleText } from '../../../shared/lib/testing/visibleText';
import { PARTIAL_TOTALS } from '../lib/partial';
import { ErrorDetail } from './ErrorDetail';
import { ErrorsSection } from './ErrorsSection';
import { InstallSnippet } from './InstallSnippet';
import { WaitingForData } from './Onboarding';
import { PageDetail } from './PageDetail';
import { PagesSection } from './PagesSection';
import { LimitsOffText, WebAppForm } from './WebAppForm';
import type { SectionProps } from './section';

const answer = vi.hoisted(() => {
  // constants.ts reads the page's runtime config as it loads.
  (globalThis as unknown as { window: unknown }).window = {
    location: { origin: 'https://obzly.example.com' },
  };
  return { current: {} as { data: unknown; error: Error | null; isLoading: boolean } };
});
vi.mock('../lib/useRumQuery', () => ({ useRumQuery: () => answer.current }));
// Charts need the theme and a canvas.
vi.mock('./charts', async (original) => ({
  ...(await original<object>()),
  LcpChart: () => null,
}));
vi.mock('../../../shared/api/apiHelper', async (original) => ({
  ...(await original<object>()),
  getHttpStatus: (e: { status?: number } | null) => e?.status,
}));

const nothing = () => undefined;
const props = (query: Partial<SectionProps['query']> = {}): SectionProps => ({
  projectId: 'p1',
  app: { id: 'a1' } as RumApp,
  query: { app: 'a1', range: '24h', ...query },
  refreshToken: 0,
  onRefresh: nothing,
  onFilter: nothing,
  onOpen: nothing,
  onOpenTrace: nothing,
});
const text = (node: React.ReactNode) => visibleText(renderToString(node));
const loaded = (data: unknown) => ({ data, error: null, isLoading: false });

beforeEach(() => {
  answer.current = loaded(null);
});

describe('a list that does not cover everything', () => {
  it.each([true, false])('says so for pages when partial is %s', (partial) => {
    answer.current = loaded({ pages: [], other: null, partial });
    expect(text(<PagesSection {...props()} />).includes('Rows can be missing or too low')).toBe(
      partial,
    );
  });

  it.each([true, false])('says so for errors when partial is %s', (partial) => {
    answer.current = loaded({ errors: [], partial });
    expect(text(<ErrorsSection {...props()} />).includes('Rows can be missing or too low')).toBe(
      partial,
    );
  });
});

describe('partial totals', () => {
  it('names both reasons', () => {
    expect(PARTIAL_TOTALS).toContain('hours have no numbers yet');
    expect(PARTIAL_TOTALS).toContain('storage limit removed some stored events');
  });
});

describe('an error with a filter past 24 hours', () => {
  const refused = Object.assign(new Error('Remove the filter or choose 24 hours or less'), {
    status: 400,
  });

  it('offers to remove the filter instead of trying again', () => {
    answer.current = { data: null, error: refused, isLoading: false };
    const filter = { type: 'browser', value: 'Firefox' } as const;
    const shown = text(<ErrorDetail {...props({ range: '7d', filter })} group="g1" />);
    expect(shown).toContain('Remove the filter or choose 24 hours or less');
    expect(shown).not.toContain('Try again');
  });

  it('is an ordinary failure without one', () => {
    answer.current = { data: null, error: refused, isLoading: false };
    expect(text(<ErrorDetail {...props({ range: '7d' })} group="g1" />)).toContain('Try again');
  });
});

describe('a page without parts of LCP', () => {
  const dist = { p75: null, count: 0, good: 0, needsImprovement: 0, poor: 0 };
  const vitals = { lcp: dist, inp: dist, cls: dist };
  const totals = { views: 3, sessions: 2 };
  const shownFor = (range: RumRange) => {
    answer.current = loaded({
      overview: {
        vitals,
        previousVitals: null,
        totals,
        series: [],
        releases: [],
        bucketSeconds: 3600,
      },
      lcpParts: null,
      lcpElement: null,
      requests: [],
    });
    return text(<PageDetail {...props({ range })} page="/cart" />);
  };

  it.each(['1h', '24h'] as const)('was not measured by the browsers in %s', (range) => {
    expect(shownFor(range)).toContain('Not reported by the browsers in this range');
    expect(shownFor(range)).not.toContain('Try 24 hours or less');
  });

  it.each(['7d', '30d'] as const)('is not available for %s', (range) => {
    expect(shownFor(range)).toContain('Try 24 hours or less');
  });
});

describe('setting up a web app', () => {
  it('starts with trace links off and says what they can break', () => {
    const html = renderToString(
      <WebAppForm
        projectId="p1"
        canManage
        onSaved={nothing}
        onDeleted={nothing}
        onCancel={nothing}
      />,
    );
    expect(visibleText(html)).toContain('redirects to another website can then fail');
    // Only shown with trace links on.
    expect(visibleText(html)).not.toContain('Also link requests to');
  });

  it('shows how to start after consent, only when it waits for it', () => {
    const app = { publicKey: 'obz_rum_EXAMPLE', waitForConsent: true } as RumApp;
    const target = { address: 'https://obzly.example.com' };
    const shown = text(<InstallSnippet app={app} target={target} />);
    expect(shown).toContain('window.obzlyRum?.start()');
    expect(shown).toContain('onload="obzlyRum.start()"');
    expect(
      text(<InstallSnippet app={{ ...app, waitForConsent: false }} target={target} />),
    ).not.toContain('obzlyRum.start()');
  });

  it('does not claim that nothing at all is sent before consent', () => {
    const app = { name: 'contoso-shop', publicKey: 'k', waitForConsent: true } as RumApp;
    const shown = text(<WaitingForData app={app} target={{ address: 'https://a.example' }} />);
    expect(shown).toContain('no visitor data is sent until your page calls obzlyRum.start()');
    expect(shown).not.toContain('nothing is sent');
  });

  it('suggests another host only while the snippet has none of its own', () => {
    const app = { publicKey: 'k' } as RumApp;
    const target = { address: 'https://rum.example.com' };
    const advice = 'use that one in the script instead';
    expect(text(<InstallSnippet app={app} target={target} />)).toContain(advice);
    expect(
      text(<InstallSnippet app={app} target={{ ...target, isRumHost: true }} />),
    ).not.toContain(advice);
  });

  it('says what turning the rate limits off means', () => {
    const shown = text(<LimitsOffText />);
    expect(shown).toContain('safety ceiling of 10,000 events a second per Site');
    expect(shown).toContain('All web apps without rate limits share it');
    expect(shown).toContain('one web app can use at most 80% of it');
    expect(shown).toContain('log search in this project slower');
    expect(shown).toContain('daily limit no longer applies');
  });

  it.each([
    [{ rateLimitsEnabled: true, eventsToday: 3000 }, true],
    [{ rateLimitsEnabled: true, eventsToday: 2999 }, false],
    [{ rateLimitsEnabled: false, eventsToday: 3000 }, false],
    [{ rateLimitsEnabled: true, eventsToday: 900, bytesToday: 3000 * 2048 }, true],
  ])('warns that the daily limit stops today: %j is %s', (settings, warns) => {
    const app = {
      name: 'contoso-shop',
      allowedOrigins: ['https://shop.example.com'],
      traceOrigins: [] as string[],
      sampleRate: 100,
      dailyLimit: 3000,
      ...settings,
    } as RumApp;
    const shown = text(
      <WebAppForm
        projectId="p1"
        app={app}
        canManage
        onSaved={nothing}
        onDeleted={nothing}
        onCancel={nothing}
      />,
    );
    expect(shown.includes('nothing is collected until 00:00 UTC')).toBe(warns);
  });
});
