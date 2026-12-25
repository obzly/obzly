export type Point = [time: number, value: number | null];

/** Points with nothing measured on either side: a line can't show them, so they need a dot. */
export const lonePoints = (points: Point[]): Point[] =>
  points.filter(
    ([, value], i) =>
      value !== null &&
      (points[i - 1]?.[1] ?? null) === null &&
      (points[i + 1]?.[1] ?? null) === null,
  );
