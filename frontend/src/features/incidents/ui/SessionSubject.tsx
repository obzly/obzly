import { Tag, Tooltip } from 'antd';
import React from 'react';

import type { Session } from '../../../entity/correlation';
import { otherServices } from '../../../entity/correlation/model/incident';
import { useServiceColor } from '../../traces/ui/traceColors';

/** The service or monitor an incident is about, the same in the list and the detail. */
export const SessionSubject = ({ session }: { session: Session }): React.JSX.Element => {
  const serviceColor = useServiceColor();
  const others = otherServices(session);
  return (
    <span className="inline-flex flex-wrap items-center gap-1.5">
      <Tag color={serviceColor(session.serviceName)} variant="solid" className="m-0 rounded-full">
        {session.serviceName}
      </Tag>
      {session.monitorId && <Tag className="m-0 rounded-full">Monitor</Tag>}
      {others.length > 0 && (
        <Tooltip title={`Also in ${others.join(', ')}`}>
          <Tag
            className="m-0 rounded-full"
            tabIndex={0}
            aria-label={`Also in ${others.join(', ')}`}
          >
            +{others.length}
          </Tag>
        </Tooltip>
      )}
    </span>
  );
};

export const OngoingMark = (): React.JSX.Element => (
  <span className="inline-flex items-center gap-1.5 text-xs font-medium whitespace-nowrap text-red-600 dark:text-red-400">
    <span aria-hidden="true" className="h-1.5 w-1.5 rounded-full bg-red-500 dark:bg-red-400" />
    Ongoing
  </span>
);
