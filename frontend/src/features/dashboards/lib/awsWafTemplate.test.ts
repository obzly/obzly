import { describe, expect, it } from 'vitest';

import type { Panel } from '../../../entity/dashboards';
import type { ConditionNode, QueryNode } from '../../../entity/query';
import { WAF_FIELDS } from '../../projects/ui/dataSources/awsWafDataSource';
import {
  HAS_WAF_RECORD,
  type WafTemplateOptions,
  awsWafTabs,
  awsWafVariables,
} from './awsWafTemplate';
import { dashboardTemplates } from './dashboardTemplates';
import { applyVariablesToPanel } from './dashboardVariables';
import { SQL_PANEL_TYPES } from './sqlPanel';

const conditionFields = (node: QueryNode | null | undefined): string[] => {
  if (!node) return [];
  if (node.type === 'condition') return node.condition ? [node.condition.field] : [];
  return (node.logic?.children ?? []).flatMap(conditionFields);
};

const hasCondition = (node: QueryNode | null | undefined, wanted: ConditionNode): boolean =>
  !!node &&
  (node.type === 'condition'
    ? JSON.stringify(node.condition) === JSON.stringify(wanted)
    : node.logic?.operator === 'and' &&
      node.logic.children.some((child) => hasCondition(child, wanted)));

const serviceIs = (value: string): ConditionNode => ({
  field: 'service_name',
  operator: 'equals',
  value,
});

const isWafOnly = (node: QueryNode | null | undefined) => hasCondition(node, serviceIs('aws-waf'));

const panelsOf = (options?: WafTemplateOptions): Panel[] =>
  awsWafTabs(options).flatMap((tab) => tab.panels);

const withoutIds = (panels: Panel[]) => panels.map((panel) => ({ ...panel, id: '' }));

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

  it('puts the chosen service into every query and SQL, and nowhere the usual one', () => {
    for (const panel of panelsOf({ service: 'aws-waf-eu' })) {
      expect(hasCondition(panel.query, serviceIs('aws-waf-eu')), panel.title).toBe(true);
      if (panel.source === 'logs_sql') {
        expect(panel.sql).toContain("'$.service_name') = 'aws-waf-eu'");
      }
      expect(JSON.stringify(panel), panel.title).not.toContain("'aws-waf'");
    }
    expect(awsWafVariables('aws-waf-eu')[0]).toMatchObject({
      source: 'logField',
      logFieldName: 'webaclId',
      logServiceName: 'aws-waf-eu',
    });
  });

  it('keeps a name with quotes, spaces and $ one SQL string', () => {
    const service = "o'hara  x') OR 1=1 -- $& $1";
    for (const panel of panelsOf({ service })) {
      expect(hasCondition(panel.query, serviceIs(service)), panel.title).toBe(true);
      if (panel.source !== 'logs_sql') continue;
      const literal = "= 'o''hara  x'') OR 1=1 -- $& $1'";
      expect(panel.sql, panel.title).toContain(literal);
      // Without the literal it is the same statement as for any other service.
      const usual = sqlPanels.find((p) => p.title === panel.title)!;
      expect(panel.sql!.split(literal)).toEqual(usual.sql!.split("= 'aws-waf'"));
    }
  });

  it('reads every log with a WAF record when all services are chosen', () => {
    for (const panel of panelsOf({ service: null })) {
      expect(hasCondition(panel.query, HAS_WAF_RECORD), panel.title).toBe(true);
      expect(conditionFields(panel.query)).not.toContain('service_name');
      if (panel.source === 'logs_sql') {
        expect(panel.sql).toContain("'$.webaclId') IS NOT NULL");
        expect(panel.sql).not.toContain('service_name');
      }
    }
    expect(awsWafVariables(null)[0]).not.toHaveProperty('logServiceName');
  });

  it('has every panel follow the web ACL, and none of the SQL', () => {
    const [variable] = awsWafVariables();
    const arn = 'arn:aws:wafv2:eu-west-1:123456789012:regional/webacl/contoso-shop/0a1b2c3d';
    for (const panel of panels) {
      expect(panel.sql ?? '').not.toContain('${');
      const applied = applyVariablesToPanel(panel, { [variable.key]: arn }, [variable]);
      const chosen: ConditionNode = { field: 'webaclId', operator: 'equals', value: arn };
      expect(hasCondition(applied.query, chosen), panel.title).toBe(true);
      expect(applied.sql).toBe(panel.sql);
    }
  });

  it('asks for the same as a dashboard without the variable while none is selected', () => {
    const opened = panels.map((panel) => applyVariablesToPanel(panel, {}, awsWafVariables()));
    expect(withoutIds(opened)).toEqual(withoutIds(panelsOf({ webAclVariable: false })));
    expect(JSON.stringify(opened)).not.toContain('${');
  });
});
