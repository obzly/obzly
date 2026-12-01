import { describe, expect, it } from 'vitest';

import { trendTooltip } from './trendTooltip';

const money = (amount: number) => `USD ${amount.toFixed(2)}`;

describe('trendTooltip', () => {
  it('escapes an ingested service name instead of rendering it as markup', () => {
    const html = trendTooltip(
      { day: '2026-11-30', amount: 12 },
      {
        service: '<img src=x><form action="https://attacker.example.com">',
        expected: 5,
        actual: 12,
      },
      money,
      '#e11d48',
    );

    expect(html).not.toContain('<img');
    expect(html).not.toContain('<form');
    expect(html).toContain('&lt;img src=x&gt;');
  });

  it('names the whole account when the anomaly has no service', () => {
    const html = trendTooltip(
      { day: '2026-11-30', amount: 12, estimated: true },
      { service: '', expected: 5, actual: 12 },
      money,
      '#e11d48',
    );

    expect(html).toBe(
      '<b>2026-11-30</b><br/>USD 12.00 (estimated, not final yet)<br/><span style="color:#e11d48">Anomaly: whole account expected USD 5.00, was USD 12.00</span>',
    );
  });
});
