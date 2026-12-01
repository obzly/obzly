import type { CostAnomaly, DailyPoint } from '../../../entity/cost';
import { escapeHtml } from '../../../shared/lib';

// ECharts renders the returned string as HTML, and the anomaly's service name comes
// from ingested cost rows, which a probe token or the billing export decides.
export const trendTooltip = (
  point: DailyPoint,
  anomaly: Pick<CostAnomaly, 'service' | 'expected' | 'actual'> | undefined,
  money: (amount: number) => string,
  badColor: string,
): string =>
  [
    `<b>${escapeHtml(point.day)}</b>`,
    `${escapeHtml(money(point.amount))}${point.estimated ? ' (estimated, not final yet)' : ''}`,
    anomaly
      ? `<span style="color:${badColor}">Anomaly: ${escapeHtml(anomaly.service || 'whole account')} expected ${escapeHtml(money(anomaly.expected))}, was ${escapeHtml(money(anomaly.actual))}</span>`
      : '',
  ]
    .filter(Boolean)
    .join('<br/>');
