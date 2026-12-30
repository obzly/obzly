// A Logs search as a tree, to keep it within what a search may hold (logs_core.CheckQueryComplexity).

export type SearchNode = string | { op: 'and' | 'or' | 'not'; items: SearchNode[] };

/** Conditions and groups one search may have, and one group. */
export const MAX_SEARCH_NODES = 50;
const MAX_GROUP_ITEMS = 20;

type Maybe = SearchNode | undefined;

const combine = (op: 'and' | 'or', nodes: Maybe[]): Maybe => {
  const items: SearchNode[] = [];
  for (const node of nodes) {
    if (node === undefined) continue;
    for (const item of typeof node !== 'string' && node.op === op ? node.items : [node]) {
      if (typeof item !== 'string' || !items.includes(item)) items.push(item);
    }
  }
  return items.length > 1 ? { op, items } : items[0];
};

export const and = (...nodes: Maybe[]): Maybe => combine('and', nodes);
export const or = (...nodes: Maybe[]): Maybe => combine('or', nodes);
export const not = (node: Maybe): Maybe =>
  node === undefined ? undefined : { op: 'not', items: [node] };

/** A group too wide for one is split into groups of its own kind. */
const inGroups = (node: SearchNode): SearchNode => {
  if (typeof node === 'string') return node;
  const items = node.items.map(inGroups);
  if (items.length <= MAX_GROUP_ITEMS) return { op: node.op, items };
  const groups: SearchNode[] = [];
  for (let i = 0; i < items.length; i += MAX_GROUP_ITEMS) {
    const part = items.slice(i, i + MAX_GROUP_ITEMS);
    groups.push(part.length > 1 ? { op: node.op, items: part } : part[0]);
  }
  return { op: node.op, items: groups };
};

const count = (node: SearchNode): number =>
  typeof node === 'string' ? 1 : node.items.reduce((sum, item) => sum + count(item), 1);

export const searchSize = (node: Maybe): number => (node === undefined ? 0 : count(inGroups(node)));

const text = (node: SearchNode, nested: boolean): string => {
  if (typeof node === 'string') return node;
  if (node.op === 'not') return `NOT ${text(node.items[0], true)}`;
  const joined = node.items.map((item) => text(item, true)).join(` ${node.op.toUpperCase()} `);
  return nested ? `(${joined})` : joined;
};

export const searchText = (node: SearchNode): string => text(inGroups(node), false);
