import type { JSX } from 'react';

import { rumApi } from '../../../entity/rum';
import { Card } from '../../../shared/ui/v2';
import { PARTIAL_ERRORS } from '../lib/partial';
import { useRumQuery } from '../lib/useRumQuery';
import { FilterUnavailable, PartialNote, QueryBody } from './parts';
import { type SectionProps, loadKey } from './section';
import { ErrorsTable } from './tables';

export const ErrorsSection = (props: SectionProps): JSX.Element => {
  const { projectId, query, onRefresh, onOpen } = props;
  const errors = useRumQuery((signal) => rumApi.errors(projectId, query, signal), loadKey(props));
  return (
    <QueryBody query={errors} onRetry={onRefresh}>
      {(data) => (
        <>
          {data.errors && data.partial && <PartialNote>{PARTIAL_ERRORS}</PartialNote>}
          <Card
            title="Errors"
            subtitle="The same error is grouped, even when ids or numbers in the message differ"
          >
            {data.errors ? (
              <ErrorsTable
                rows={data.errors}
                onOpen={(group) => onOpen({ kind: 'error', group })}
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
