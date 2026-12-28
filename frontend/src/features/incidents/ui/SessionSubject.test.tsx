import { renderToString } from 'react-dom/server';
import { describe, expect, it, vi } from 'vitest';

import type { Session } from '../../../entity/correlation';
import { visibleText } from '../../../shared/lib/testing/visibleText';
import { SessionSubject } from './SessionSubject';

// The theme provider isn't needed for the text.
vi.mock('../../traces/ui/traceColors', () => ({ useServiceColor: () => () => '#009966' }));

const text = (extra: Partial<Session>) =>
  visibleText(
    renderToString(
      <SessionSubject
        session={{
          id: 's1',
          projectId: 'p1',
          serviceName: 'checkout',
          windowStart: '2026-12-29T10:00:00Z',
          windowEnd: '2026-12-29T11:00:00Z',
          triggerType: 'error_log',
          createdAt: '2026-12-29T10:00:00Z',
          ...extra,
        }}
      />,
    ),
  );

describe('SessionSubject', () => {
  it('shows a lone service, also from an older Site', () => {
    expect(text({})).toBe('checkout');
    expect(text({ services: ['checkout'] })).toBe('checkout');
  });

  it('counts the other services', () => {
    expect(text({ services: ['cart', 'checkout', 'payments'] })).toMatch(/^checkout\s*\+\s*2$/);
  });

  it('marks a monitor', () => {
    expect(text({ serviceName: 'Contoso home page', monitorId: 'm1' })).toMatch(
      /^Contoso home page\s*Monitor$/,
    );
  });
});
