import { describe, expect, it } from 'vitest';

import type { Panel } from '../../../entity/dashboards';
import type { QueryNode } from '../../../entity/query';
import { applyVariablesToPanel } from './dashboardVariables';
import { logFieldValuesPanel } from './logFieldVariable';

const is = (field: string, value: string | string[]): QueryNode => ({
  type: 'condition',
  condition: { field, operator: Array.isArray(value) ? 'in' : 'equals', value },
});
const group = (operator: 'and' | 'or' | 'not', ...children: QueryNode[]): QueryNode => ({
  type: 'logical',
  logic: { operator, children },
});

const service = is('service_name', 'aws-waf-eu');
const blocked = is('action', 'BLOCK');
const webAcl = is('webaclId', '${webacl}');

const panel = (query: QueryNode | null): Panel => ({
  id: 'p1',
  title: 'Requests',
  type: 'stat',
  source: 'logs',
  query,
  gridPos: { x: 0, y: 0, w: 2, h: 4 },
});

const VARIABLES = [{ key: 'webacl' }];

describe('applyVariablesToPanel', () => {
  // The same cases as variables_test.go: the browser and Keep fast must make the same query.
  it.each<[string, QueryNode, QueryNode | null]>([
    ['alone', webAcl, null],
    ['one left', group('and', service, webAcl), service],
    ['two left', group('and', service, blocked, webAcl), group('and', service, blocked)],
    ['nested', group('and', service, group('or', webAcl)), service],
    ['negated', group('and', service, group('not', webAcl)), service],
    ['negation kept', group('and', group('not', blocked), webAcl), group('not', blocked)],
    ['nothing to leave', group('and', service), group('and', service)],
    ['other text', is('message', '${HOME}'), is('message', '${HOME}')],
    ['part of a value', is('host', 'a-${webacl}'), is('host', 'a-${webacl}')],
    ['list of unset', is('webaclId', ['${webacl}']), null],
    ['list with a value', is('webaclId', ['${webacl}', 'x']), is('webaclId', ['${webacl}', 'x'])],
  ])('leaves out filters on an unset variable: %s', (_name, saved, want) => {
    const before = structuredClone(saved);
    expect(applyVariablesToPanel(panel(saved), {}, VARIABLES).query).toEqual(want);
    expect(saved).toEqual(before);
  });

  it('fills a selected value in as a value, whatever it holds', () => {
    const value = `x' OR "1"="1 $& \${webacl}`;
    const applied = applyVariablesToPanel(
      panel(group('and', service, webAcl)),
      { webacl: value },
      VARIABLES,
    );
    expect(applied.query).toEqual(group('and', service, is('webaclId', value)));
  });

  it('keeps an unset PromQL variable as =~".*"', () => {
    const metrics: Panel = { ...panel(null), source: 'metrics', promQuery: 'up{job=~"${job}"}' };
    expect(applyVariablesToPanel(metrics, {}, [{ key: 'job' }]).promQuery).toBe('up{job=~".*"}');
  });
});

describe('logFieldValuesPanel', () => {
  const variable = { key: 'webacl', label: 'Web ACL', source: 'logField' as const };

  it('groups the logs of its service by the field', () => {
    const values = logFieldValuesPanel({
      ...variable,
      logFieldName: 'webaclId',
      logServiceName: 'aws-waf-eu',
    });
    expect(values).toMatchObject({ source: 'logs', groupField: 'webaclId', query: service });
  });

  it('reads only logs with the field when no service is set', () => {
    expect(logFieldValuesPanel({ ...variable, logFieldName: 'webaclId' }).query).toEqual({
      type: 'condition',
      condition: { field: 'webaclId', operator: 'exists', value: null },
    });
  });
});
