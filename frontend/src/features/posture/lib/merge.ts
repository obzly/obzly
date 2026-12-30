// A control plane asks every Site and adds the answers up; a Site that fails is reported beside
// the result, never counted as nothing.
import type {
  CoverageRow,
  Finding,
  PostureFacets,
  PostureSummary,
  ScorePoint,
  Severity,
  StandardScore,
  TrendsResponse,
} from '../../../entity/posture';
import type { CostSite, SiteOutcome } from '../../cost';

export const SEVERITIES: Severity[] = ['critical', 'high', 'medium', 'low', 'informational'];

export const SEVERITY_COLOR: Record<Severity, string> = {
  critical: '#be123c',
  high: '#dc2626',
  medium: '#f59e0b',
  low: '#3b82f6',
  informational: '#9ca3af',
};

export const SEVERITY_LABEL: Record<Severity, string> = {
  critical: 'Critical',
  high: 'High',
  medium: 'Medium',
  low: 'Low',
  informational: 'Info',
};

export interface SiteFinding extends Finding, CostSite {}

export interface SiteCoverageRow extends CoverageRow, CostSite {}

const succeeded = <T>(outcomes: SiteOutcome<T>[]): T[] =>
  outcomes.flatMap((outcome) => (outcome.value === undefined ? [] : [outcome.value]));

const percent = (part: number, whole: number) =>
  whole ? Math.round((part / whole) * 1000) / 10 : 0;

export const mergeSummary = (outcomes: SiteOutcome<PostureSummary>[]): PostureSummary => {
  const summaries = succeeded(outcomes);
  const standards = new Map<string, StandardScore & { trends: ScorePoint[][] }>();
  const merged: PostureSummary = {
    standards: [],
    open: {},
    suppressed: 0,
    resolved30d: 0,
    coverage: { native: 0, fallback: 0, baseline: 0, notCovered: 0, stale: 0 },
  };
  for (const summary of summaries) {
    for (const [severity, count] of Object.entries(summary.open)) {
      merged.open[severity as Severity] = (merged.open[severity as Severity] ?? 0) + (count ?? 0);
    }
    merged.suppressed += summary.suppressed;
    if (summary.notRead) merged.notRead = (merged.notRead ?? 0) + summary.notRead;
    merged.resolved30d += summary.resolved30d;
    for (const key of Object.keys(merged.coverage) as (keyof PostureSummary['coverage'])[]) {
      merged.coverage[key] += summary.coverage[key];
    }
    if (summary.lastScanAt && (!merged.lastScanAt || summary.lastScanAt > merged.lastScanAt)) {
      merged.lastScanAt = summary.lastScanAt;
    }
    for (const score of summary.standards) {
      const existing = standards.get(score.standard);
      if (!existing) {
        standards.set(score.standard, {
          ...score,
          sources: [...score.sources],
          trends: [],
        });
      } else {
        existing.passed += score.passed;
        existing.failed += score.failed;
        existing.evaluated += score.evaluated;
        existing.sources = [...new Set([...existing.sources, ...score.sources])].sort();
      }
      standards.get(score.standard)!.trends.push(score.trend ?? []);
    }
  }
  // Each Site's reason, named by its Site when there are several.
  const reasons = new Map<string, { site: string; reason: string }[]>();
  for (const outcome of outcomes) {
    for (const score of outcome.value?.standards ?? []) {
      if (score.reason) {
        reasons.set(score.standard, [
          ...(reasons.get(score.standard) ?? []),
          { site: outcome.site.siteName || outcome.site.siteId, reason: score.reason },
        ]);
      }
    }
  }
  merged.standards = [...standards.values()].map(({ trends, ...score }) => ({
    ...score,
    reason: joinReasons(reasons.get(score.standard) ?? []),
    percent: percent(score.passed, score.evaluated),
    trend: mergeScoreTrends(trends),
  }));
  return merged;
};

const average = (values: number[]) =>
  Math.round((values.reduce((a, b) => a + b, 0) / values.length) * 10) / 10;

/**
 * The Sites' trends as one: each day adds up the controls of every Site's latest point by then, as
 * the score itself does. Percents are averaged when a Site doesn't send its controls.
 */
const mergeScoreTrends = (trends: ScorePoint[][]): ScorePoint[] => {
  const days = [...new Set(trends.flat().map((point) => point.day))].sort();
  return days.map((day) => {
    const points = trends.flatMap((trend) => trend.filter((point) => point.day <= day).slice(-1));
    if (points.some((point) => point.evaluated === undefined)) {
      const onDay = points.filter((point) => point.day === day);
      return { day, percent: average(onDay.map((point) => point.percent)) };
    }
    const passed = points.reduce((sum, point) => sum + (point.passed ?? 0), 0);
    const evaluated = points.reduce((sum, point) => sum + (point.evaluated ?? 0), 0);
    return { day, percent: percent(passed, evaluated), passed, evaluated };
  });
};

export const mergeFacets = (outcomes: SiteOutcome<PostureFacets>[]): PostureFacets => {
  const dimensions: Record<
    string,
    Map<string, { value: string; label?: string; count: number }>
  > = {};
  for (const response of succeeded(outcomes)) {
    for (const [dimension, values] of Object.entries(response.dimensions)) {
      const merged = (dimensions[dimension] ??= new Map());
      for (const value of values) {
        const existing = merged.get(value.value);
        if (existing) existing.count += value.count;
        else merged.set(value.value, { ...value });
      }
    }
  }
  return {
    dimensions: Object.fromEntries(
      Object.entries(dimensions).map(([dimension, values]) => [
        dimension,
        [...values.values()].sort((a, b) => b.count - a.count),
      ]),
    ),
  };
};

export const mergeTrends = (outcomes: SiteOutcome<TrendsResponse>[]): TrendsResponse => {
  const responses = succeeded(outcomes);
  if (responses.length === 0) return { periods: [] };
  return {
    periods: responses[0].periods.map((first, index) => {
      const periods = responses.map((response) => response.periods[index]).filter(Boolean);
      const open: Partial<Record<Severity, number>> = {};
      const standards = [...new Set(periods.flatMap((period) => Object.keys(period.scores)))];
      for (const period of periods) {
        for (const [severity, count] of Object.entries(period.open)) {
          open[severity as Severity] = (open[severity as Severity] ?? 0) + (count ?? 0);
        }
      }
      return {
        ...first,
        open,
        opened: periods.reduce((sum, period) => sum + period.opened, 0),
        resolved: periods.reduce((sum, period) => sum + period.resolved, 0),
        scores: Object.fromEntries(
          standards.map((standard) => {
            const scored = periods.filter((period) => period.scores[standard] !== undefined);
            const counts = scored.flatMap((period) => period.scoreCounts?.[standard] ?? []);
            return [
              standard,
              counts.length === scored.length
                ? percent(
                    counts.reduce((sum, count) => sum + count.passed, 0),
                    counts.reduce((sum, count) => sum + count.evaluated, 0),
                  )
                : average(scored.map((period) => period.scores[standard])),
            ];
          }),
        ),
      };
    }),
  };
};

export const mergeCoverage = (outcomes: SiteOutcome<CoverageRow[]>[]): SiteCoverageRow[] =>
  outcomes.flatMap((outcome) => (outcome.value ?? []).map((row) => ({ ...row, ...outcome.site })));

/** Fills a baseline check's {name}, {region} and {resourceGroup} from the finding. */
export const fillRemediation = (text: string, finding: Finding): string => {
  const values: Record<string, string> = {
    name: finding.evidence.name || finding.resourceKey.split(/[/:]/).pop() || '<name>',
    region: finding.region === 'global' ? '<region>' : finding.region,
    resourceGroup: finding.evidence.resourceGroup || '<resource group>',
  };
  return text.replace(/\{(name|region|resourceGroup)\}/g, (_, key: string) => values[key]);
};

const joinReasons = (list: { site: string; reason: string }[]): string | undefined => {
  if (list.length === 0) return undefined;
  if (list.length === 1) return list[0].reason;
  return list.map((item) => `${item.site}: ${item.reason}`).join('; ');
};

/** "Native", "Obzly baseline" or "Mixed" for a standard's sources. */
export const sourcesLabel = (sources: string[]): string =>
  sources.length > 1 ? 'Mixed' : sources[0] === 'baseline' ? 'Obzly baseline' : 'Native';
