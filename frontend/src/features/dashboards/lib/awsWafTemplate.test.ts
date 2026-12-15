import { describe, expect, it } from 'vitest';

import type { Panel } from '../../../entity/dashboards';
import type { QueryNode } from '../../../entity/query';
import { WAF_FIELDS } from '../../projects/ui/dataSources/awsWafDataSource';
import { awsWafTabs } from './awsWafTemplate';
import { dashboardTemplates } from './dashboardTemplates';
import { SQL_PANEL_TYPES } from './sqlPanel';

const conditionFields = (node: QueryNode | null | undefined): string[] => {
  if (!node) return [];
  if (node.type === 'condition') return node.condition ? [node.condition.field] : [];
  return (node.logic?.children ?? []).flatMap(conditionFields);
};

const isWafOnly = (node: QueryNode | null | undefined): boolean =>
  !!node &&
  (node.type === 'condition'
    ? node.condition?.field === 'service_name' && node.condition.value === 'aws-waf'
    : node.logic?.operator === 'and' && node.logic.children.some(isWafOnly));

describe('AWS WAF template', () => {
  const tabs = awsWafTabs();
  const panels: Panel[] = tabs.flatMap((tab) => tab.panels);
  const logPanels = panels.filter((panel) => panel.source === 'logs');
  const sqlPanels = panels.filter((panel) => panel.source === 'logs_sql');

  it('is offered under Dashboard Presets', () => {
    expect(dashboardTemplates.some((template) => template.key === 'aws-waf')).toBe(true);
  });

  it('reads only WAF logs', () => {
    for (const panel of logPanels) expect(isWafOnly(panel.query)).toBe(true);
    for (const panel of sqlPanels) {
      expect(isWafOnly(panel.query), `${panel.title}: pre-filter`).toBe(true);
      expect(panel.sql).toContain("'$.service_name') = 'aws-waf'");
    }
  });

  it('only uses fields the WAF data source copies', () => {
    const known = new Set([...Object.keys(WAF_FIELDS), 'service_name']);
    for (const panel of logPanels) {
      const used = [...conditionFields(panel.query), panel.groupField, panel.measureField].filter(
        (name): name is string => !!name,
      );
      for (const name of used) expect(known, `${panel.title}: ${name}`).toContain(name);
    }
  });

  it('gives SQL panels a kind and query SQL mode accepts', () => {
    for (const panel of sqlPanels) {
      expect(SQL_PANEL_TYPES).toContain(panel.type);
      expect(panel.sql).toMatch(/^SELECT /);
      expect(panel.sql!.length).toBeLessThan(10_000);
    }
  });

  it('lays each tab out without overlaps, inside 12 columns', () => {
    for (const tab of tabs) {
      const taken = new Set<string>();
      for (const { gridPos: g, title } of tab.panels) {
        expect(g.x + g.w, title).toBeLessThanOrEqual(12);
        for (let x = g.x; x < g.x + g.w; x++) {
          for (let y = g.y; y < g.y + g.h; y++) {
            expect(taken.has(`${x},${y}`), `${tab.title}: ${title}`).toBe(false);
            taken.add(`${x},${y}`);
          }
        }
      }
    }
  });

  it('gives every panel its own id', () => {
    expect(new Set(panels.map((panel) => panel.id)).size).toBe(panels.length);
  });
});
