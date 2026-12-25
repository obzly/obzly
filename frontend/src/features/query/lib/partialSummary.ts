import dayjs from 'dayjs';

import type { LogQueryResponse } from '../../../entity/query';

/** The line above the results of a search that couldn't read everything (partial). */
export const partialSummary = (
  { logs, searchedThrough }: Pick<LogQueryResponse, 'logs' | 'searchedThrough'>,
  queryType: string,
): string => {
  const count = logs.length.toLocaleString();
  return searchedThrough
    ? `Found ${count} logs ${queryType} - the search stopped at its time limit, having searched back to ${dayjs(searchedThrough).format('MMM D, HH:mm')}. Narrow the time range or add a filter to search further.`
    : `Showing ${count} logs ${queryType} - some logs of the last minutes could not be read in time and may be missing. Search again in a moment.`;
};
