export interface ColumnPart {
  label: string;
  value: number;
}

/**
 * A chart column's tooltip: its heading with the total, then its parts,
 * biggest first (the rest summed up after `top`). Parts without a value are
 * left out, and a chart of one part has no list.
 */
export const columnTitle = (
  heading: string,
  parts: ColumnPart[],
  format: (value: number) => string,
  top = 8,
): string => {
  const total = parts.reduce((sum, part) => sum + part.value, 0);
  const present =
    parts.length > 1
      ? parts.filter((part) => part.value > 0).sort((a, b) => b.value - a.value)
      : [];
  const rest = present.slice(top).reduce((sum, part) => sum + part.value, 0);
  return [
    `${heading}: ${format(total)}`,
    ...present.slice(0, top).map((part) => `${part.label}: ${format(part.value)}`),
    ...(rest > 0 ? [`and ${present.length - top} more: ${format(rest)}`] : []),
  ].join('\n');
};
