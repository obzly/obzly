import type { Panel, Variable } from '../../../entity/dashboards';
import type { ConditionNode, QueryNode } from '../../../entity/query';

// Substitutes ${key} tokens with each variable's selected value right before a panel query is
// sent; the backend stores the tokens untouched (dashboards_models.Variable).
const VARIABLE_TOKEN = /\$\{(\w+)\}/g;

const isSet = (values: Record<string, string>, key: string) =>
  Object.prototype.hasOwnProperty.call(values, key);

function substitute(value: string, values: Record<string, string>): string {
  return value.replace(VARIABLE_TOKEN, (token, key: string) =>
    isSet(values, key) ? values[key] : token,
  );
}

function substituteConditionValue(
  value: ConditionNode['value'],
  values: Record<string, string>,
): ConditionNode['value'] {
  if (typeof value === 'string') return substitute(value, values);
  if (Array.isArray(value)) return value.map((v) => substitute(v, values));
  return value;
}

function substituteQueryNode(node: QueryNode, values: Record<string, string>): QueryNode {
  if (node.type === 'condition' && node.condition) {
    return {
      ...node,
      condition: {
        ...node.condition,
        value: substituteConditionValue(node.condition.value, values),
      },
    };
  }
  if (node.type === 'logical' && node.logic) {
    return {
      ...node,
      logic: {
        ...node.logic,
        children: node.logic.children.map((child) => substituteQueryNode(child, values)),
      },
    };
  }
  return node;
}

const ONLY_VARIABLE = /^\$\{(\w+)\}$/;

/**
 * The query without the conditions whose value is only a variable nobody has set: unset means
 * "all". A group with one child left becomes that child. The Site does the same for dashboards
 * it keeps fast (WithoutUnsetConditions in variables.go): the two must make the same query.
 */
function withoutUnsetConditions(node: QueryNode, unset: Set<string>): QueryNode | null {
  const isUnset = (value: unknown) => {
    const key = typeof value === 'string' ? ONLY_VARIABLE.exec(value)?.[1] : undefined;
    return key !== undefined && unset.has(key);
  };
  if (node.type === 'condition' && node.condition) {
    const { value } = node.condition;
    const leftOut = Array.isArray(value)
      ? value.length > 0 && value.every(isUnset)
      : isUnset(value);
    return leftOut ? null : node;
  }
  if (node.type !== 'logical' || !node.logic) return node;

  const { operator, children } = node.logic;
  const kept = children.map((child) => withoutUnsetConditions(child, unset));
  if (kept.every((child, i) => child === children[i])) return node;
  const left = kept.filter((child) => child !== null);
  if (left.length === 0) return null;
  if (left.length === 1 && operator !== 'not') return left[0];
  return { ...node, logic: { ...node.logic, children: left } };
}

/**
 * The panel with the selected values filled in. `variables` are the dashboard's: a log filter on
 * one of them without a value is left out, and any other ${text} is searched for as it is.
 */
export function applyVariablesToPanel(
  panel: Panel,
  values: Record<string, string>,
  variables: Pick<Variable, 'key'>[] = [],
): Panel {
  let result = panel;

  if (result.promQuery) {
    // An unset variable means "all" in PromQL, like Grafana's All option: use it as =~"${key}".
    const promQuery = substitute(result.promQuery, values).replace(VARIABLE_TOKEN, '.*');
    result = { ...result, promQuery };
  }

  const unset = new Set(variables.map((v) => v.key).filter((key) => !isSet(values, key)));
  if (result.query && unset.size > 0) {
    result = { ...result, query: withoutUnsetConditions(result.query, unset) };
  }

  if (Object.keys(values).length === 0) return result;

  if (result.query) {
    result = { ...result, query: substituteQueryNode(result.query, values) };
  }
  if (result.serviceName) {
    result = { ...result, serviceName: substitute(result.serviceName, values) };
  }
  if (result.operationName) {
    result = { ...result, operationName: substitute(result.operationName, values) };
  }

  return result;
}
