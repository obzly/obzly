import { FunctionOutlined } from '@ant-design/icons';
import { Select } from 'antd';
import React, { useEffect, useState } from 'react';

import { type Variable } from '../../../entity/dashboards';
import { metricApi } from '../../../entity/metrics';
import { traceApi } from '../../../entity/traces';
import type { TimeRange } from '../../query';
import { LogFieldVariableSelect } from './LogFieldVariableSelect';

interface Props {
  projectId: string;
  variables: Variable[];
  timeRange: TimeRange;
  values: Record<string, string>;
  onChange: (values: Record<string, string>) => void;
}

// One dropdown per author-defined variable; opt-in per dashboard, alongside
// the fixed DashboardFilterBarComponent.
export const VariableBarComponent = ({
  projectId,
  variables,
  timeRange,
  values,
  onChange,
}: Props): React.JSX.Element | null => {
  const [options, setOptions] = useState<Record<string, string[]>>({});

  useEffect(() => {
    setOptions({});

    variables.forEach((variable) => {
      if (variable.source === 'static') {
        setOptions((prev) => ({ ...prev, [variable.key]: variable.staticValues ?? [] }));
      } else if (variable.source === 'metricLabel' && variable.metricLabelName) {
        metricApi
          .listLabelValues(projectId, { labelName: variable.metricLabelName })
          .then((r) => setOptions((prev) => ({ ...prev, [variable.key]: r.values })))
          .catch(() => setOptions((prev) => ({ ...prev, [variable.key]: [] })));
      } else if (variable.source === 'services') {
        traceApi
          .listServices(projectId)
          .then((r) => setOptions((prev) => ({ ...prev, [variable.key]: r.services })))
          .catch(() => setOptions((prev) => ({ ...prev, [variable.key]: [] })));
      }
    });
  }, [projectId, variables]);

  if (variables.length === 0) return null;

  const select = (key: string, value: string | undefined) => {
    const next = { ...values };
    if (value) {
      next[key] = value;
    } else {
      delete next[key];
    }
    onChange(next);
  };

  return (
    <div role="group" aria-label="Variables" className="flex flex-wrap items-center gap-2">
      <FunctionOutlined className="text-gray-500 dark:text-gray-400" />
      {variables.map((variable) =>
        variable.source === 'logField' ? (
          <LogFieldVariableSelect
            key={JSON.stringify([projectId, variable, timeRange.from, timeRange.to])}
            projectId={projectId}
            variable={variable}
            timeRange={timeRange}
            value={values[variable.key]}
            onChange={(value) => select(variable.key, value)}
          />
        ) : (
          <Select
            size="small"
            key={variable.key}
            allowClear
            showSearch
            placeholder={variable.label || variable.key}
            className="w-40"
            value={values[variable.key]}
            onChange={(value) => select(variable.key, value)}
            options={(options[variable.key] ?? []).map((v) => ({ value: v, label: v }))}
          />
        ),
      )}
    </div>
  );
};
