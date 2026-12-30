import type { Panel, Variable } from '../../../entity/dashboards';

const MAX_VALUES = 500;

/**
 * The query for a logField variable's values: a "requests by field" panel, so on a dashboard
 * that is kept fast its finished hours come from the cache.
 */
export function logFieldValuesPanel(variable: Variable): Panel {
  const field = variable.logFieldName ?? '';
  return {
    id: `variable-${variable.key}`,
    title: variable.label,
    type: 'rankedList',
    source: 'logs',
    groupField: field,
    limit: MAX_VALUES,
    query: {
      type: 'condition',
      condition: variable.logServiceName
        ? { field: 'service_name', operator: 'equals', value: variable.logServiceName }
        : { field, operator: 'exists', value: null },
    },
    gridPos: { x: 0, y: 0, w: 4, h: 4 },
  };
}
