import { renderToString } from 'react-dom/server';
import { describe, expect, it, vi } from 'vitest';

import type { RumDist, RumSessionEvent } from '../../../entity/rum';
import { visibleText } from '../../../shared/lib/testing/visibleText';
import { Timeline } from './SessionDetail';
import { TraceLink, VisitorText, VitalCard, VitalValue } from './parts';

// constants.ts reads the page's runtime config as it loads.
vi.hoisted(() => {
  (globalThis as unknown as { window: unknown }).window = {
    location: { origin: 'https://obzly.example.com' },
  };
});

const render = (node: React.ReactNode) => renderToString(node);

const nothing: RumDist = { p75: null, count: 0, good: 0, needsImprovement: 0, poor: 0 };

const event = (overrides: Partial<RumSessionEvent>): RumSessionEvent => ({
  at: '2026-12-25T13:38:04Z',
  type: 'request',
  page: '/cart',
  message: null,
  name: null,
  group: null,
  method: 'GET',
  url: 'https://evil.example.net/x',
  status: 200,
  durationMs: 12,
  lcp: null,
  traceId: null,
  ...overrides,
});

describe('text from visitors', () => {
  it('is shown as text, never as markup or a link', () => {
    const html = render(
      <Timeline
        events={[
          event({ type: 'error', name: 'Error', message: '<img src=x onerror=alert(1)>' }),
          event({ url: 'javascript:alert(1)' }),
          event({}),
        ]}
        onOpen={() => undefined}
        onOpenTrace={() => undefined}
      />,
    );
    expect(html).not.toContain('<img');
    expect(html).not.toContain('<a ');
    expect(html).not.toContain('href');
    expect(visibleText(html)).toContain('Error: <img src=x onerror=alert(1)>');
    expect(visibleText(html)).toContain('GET https://evil.example.net/x');
  });

  it('is isolated from the text around it and cut, with a tab stop to read the rest', () => {
    const html = render(<VisitorText text={'x'.repeat(50)} max={10} />);
    expect(html).toMatch(/^<bdi[^>]*tabindex="0"/i);
    expect(visibleText(html)).toBe(`${'x'.repeat(9)}…`);
    expect(render(<VisitorText text="/cart" />)).not.toMatch(/tabindex/i);
  });
});

describe('vitals', () => {
  it('are never 0 when nothing was reported', () => {
    const card = visibleText(
      render(<VitalCard vital="cls" meaning="layout shift" dist={nothing} />),
    );
    expect(card).toContain('Not reported');
    expect(card).not.toContain('0%');
    expect(visibleText(render(<VitalValue vital="lcp" value={null} />))).toBe('Not reported');
  });

  it('carry their rating in words', () => {
    expect(visibleText(render(<VitalValue vital="lcp" value={4300} />))).toBe('4.3 s, poor');
    expect(
      visibleText(
        render(
          <VitalCard
            vital="inp"
            meaning="response to input"
            dist={{ p75: 240, count: 100, good: 70, needsImprovement: 22, poor: 8 }}
          />,
        ),
      ),
    ).toContain('70% good · 22% needs improvement · 8% poor');
  });
});

describe('TraceLink', () => {
  it('needs both the trace and its time', () => {
    const open = () => undefined;
    expect(
      render(<TraceLink request={{ traceId: 'ab', traceAt: null }} onOpenTrace={open} />),
    ).toBe('');
    expect(
      visibleText(
        render(
          <TraceLink
            request={{ traceId: 'ab', traceAt: '2026-12-25T13:38:04Z' }}
            onOpenTrace={open}
          />,
        ),
      ),
    ).toBe('Open trace');
  });
});
