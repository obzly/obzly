// partial in an answer means either: hours not summed up yet, or events deleted
// early to stay under a storage limit.
const WHY = 'Some hours have no numbers yet, or a storage limit removed some stored events';

export const PARTIAL_TOTALS = `${WHY}, so the totals are too low.`;
export const PARTIAL_PAGES = `${WHY}, or less visited pages were only counted together. Rows can be missing or too low.`;
export const PARTIAL_ERRORS = `${WHY}, or less frequent errors were left out. Rows can be missing or too low.`;
