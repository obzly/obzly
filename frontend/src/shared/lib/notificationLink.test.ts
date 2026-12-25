import { describe, expect, it } from 'vitest';

import { parseNotificationLink, withoutNotificationLink } from './notificationLink';

describe('parseNotificationLink', () => {
  it('reads an alert link on a Site', () => {
    expect(parseNotificationLink('?project=p1&rule=r1&site=eu-1&tab=alerts')).toEqual({
      projectId: 'p1',
      tab: 'alerts',
      siteId: 'eu-1',
      ruleId: 'r1',
      sessionId: undefined,
    });
  });

  it('reads an incident link without a Site', () => {
    expect(parseNotificationLink('?project=p1&session=s1&tab=incidents')).toEqual({
      projectId: 'p1',
      tab: 'incidents',
      siteId: undefined,
      ruleId: undefined,
      sessionId: 's1',
    });
  });

  it('reads the links MCP results carry', () => {
    const search = parseNotificationLink(
      '?project=p1&tab=search&q=level%3Aerror+service_name%3Dcheckout&from=2026-12-01T10%3A00%3A00Z' +
        '&to=2026-12-01T11%3A00%3A00.5Z&site=eu-1',
    );
    expect(search).toMatchObject({
      projectId: 'p1',
      tab: 'search',
      siteId: 'eu-1',
      query: 'level:error service_name=checkout',
      from: '2026-12-01T10:00:00Z',
      to: '2026-12-01T11:00:00.5Z',
    });
    expect(
      parseNotificationLink('?project=p1&tab=traces&trace=4bf92f35&at=2026-12-01T10%3A00%3A00Z'),
    ).toMatchObject({ tab: 'traces', traceId: '4bf92f35', at: '2026-12-01T10:00:00Z' });
    expect(parseNotificationLink('?project=p1&tab=dashboards&dashboard=d-1')).toMatchObject({
      tab: 'dashboards',
      dashboardId: 'd-1',
    });
  });

  it('reads a real users link', () => {
    expect(
      parseNotificationLink('?project=p1&tab=rum&view=errors&app=a-1&site=eu-1'),
    ).toMatchObject({ projectId: 'p1', tab: 'rum', siteId: 'eu-1', view: 'errors', appId: 'a-1' });
    expect(parseNotificationLink('?project=p1&tab=rum&view=a/b')?.view).toBeUndefined();
    expect(withoutNotificationLink('?project=p1&tab=rum&view=errors&app=a-1')).toBe('');
  });

  it('drops values that are not ids or times', () => {
    const link = parseNotificationLink('?project=p1&tab=traces&trace=a%20b&at=yesterday');
    expect(link?.traceId).toBeUndefined();
    expect(link?.at).toBeUndefined();
    expect(parseNotificationLink('?project=p1&tab=search&from=soon')?.from).toBeUndefined();
    expect(parseNotificationLink('?project=p1&tab=alerts&q=x')?.query).toBeUndefined();
  });

  it('ignores anything else', () => {
    expect(parseNotificationLink('')).toBeUndefined();
    expect(parseNotificationLink('?project=p1&tab=users')).toBeUndefined();
    expect(parseNotificationLink('?tab=alerts')).toBeUndefined();
    expect(parseNotificationLink('?project=<script>&tab=alerts')).toBeUndefined();
    expect(parseNotificationLink('?project=p1&tab=alerts&site=a/b')?.siteId).toBeUndefined();
  });
});

describe('withoutNotificationLink', () => {
  it('drops only the link parameters', () => {
    expect(withoutNotificationLink('?project=p1&tab=alerts&rule=r&site=s&keep=1')).toBe('?keep=1');
    expect(withoutNotificationLink('?project=p1&tab=incidents&session=x')).toBe('');
    expect(withoutNotificationLink('?project=p1&tab=search&q=a&from=x&to=y&theme=dark')).toBe(
      '?theme=dark',
    );
  });
});
