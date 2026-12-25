import type { JSX } from 'react';

import { rumApi } from '../../../entity/rum';
import { Card } from '../../../shared/ui/v2';
import { PARTIAL_PAGES } from '../lib/partial';
import { useRumQuery } from '../lib/useRumQuery';
import { FilterUnavailable, PartialNote, QueryBody } from './parts';
import { type SectionProps, loadKey } from './section';
import { PagesTable } from './tables';

export const PagesSection = (props: SectionProps): JSX.Element => {
  const { projectId, query, onRefresh, onOpen } = props;
  const pages = useRumQuery((signal) => rumApi.pages(projectId, query, signal), loadKey(props));
  return (
    <QueryBody query={pages} onRetry={onRefresh}>
      {(data) => (
        <>
          {data.pages && data.partial && <PartialNote>{PARTIAL_PAGES}</PartialNote>}
          <Card
            title="Pages"
            subtitle="75th percentile per page. Ids in the page address are grouped, so /products/1842 counts as /products/{id}"
          >
            {data.pages ? (
              <PagesTable
                rows={data.pages}
                other={data.other}
                withServer
                pageSize={25}
                onOpen={(page) => onOpen({ kind: 'page', page })}
              />
            ) : (
              <FilterUnavailable />
            )}
          </Card>
        </>
      )}
    </QueryBody>
  );
};
