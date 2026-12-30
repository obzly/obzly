import { Select, Spin } from 'antd';
import React, { useEffect, useMemo, useState } from 'react';

import { type Variable, dashboardApi } from '../../../entity/dashboards';
import type { TimeRange } from '../../query';
import { logFieldValuesPanel } from '../lib/logFieldVariable';
import { webAclLabels } from '../lib/webAclLabels';

interface Props {
  projectId: string;
  variable: Variable;
  timeRange: TimeRange;
  value?: string;
  onChange: (value?: string) => void;
}

type Lookup = { state: 'idle' | 'loading' | 'done' | 'failed'; values: string[] };

const IDLE: Lookup = { state: 'idle', values: [] };

/**
 * The values a log field has in the dashboard's time range. Read when the dropdown is opened,
 * as one more panel of the dashboard: a view nobody filters costs nothing extra. The caller
 * remounts it (key) for another variable or range.
 */
export const LogFieldVariableSelect = ({
  projectId,
  variable,
  timeRange,
  value,
  onChange,
}: Props): React.JSX.Element => {
  const [isOpen, setIsOpen] = useState(false);
  const [lookup, setLookup] = useState<Lookup>(IDLE);

  // A failed lookup is tried again the next time the dropdown is opened.
  useEffect(() => {
    if (!isOpen || lookup.state === 'done') return;
    const abort = new AbortController();
    setLookup({ state: 'loading', values: [] });
    dashboardApi
      .executePanelQuery(
        projectId,
        {
          panel: logFieldValuesPanel(variable),
          timeRange: { from: timeRange.from.toISOString(), to: timeRange.to.toISOString() },
        },
        abort.signal,
      )
      .then(({ buckets }) => {
        const values = buckets.map((bucket) => bucket.groupKey ?? '').filter(Boolean);
        if (!abort.signal.aborted) setLookup({ state: 'done', values });
      })
      .catch(() => {
        if (!abort.signal.aborted) setLookup({ state: 'failed', values: [] });
      });
    return () => {
      abort.abort();
      setLookup((last) => (last.state === 'loading' ? IDLE : last));
    };
  }, [isOpen, projectId, variable, timeRange]);

  const options = useMemo(() => {
    // A selected value stays readable when the range has none of its logs.
    const values =
      value && !lookup.values.includes(value) ? [...lookup.values, value] : lookup.values;
    const labels = webAclLabels(values);
    return values
      .map((v) => ({ value: v, label: labels.get(v) ?? v, title: v }))
      .sort((a, b) => a.label.localeCompare(b.label));
  }, [lookup.values, value]);

  const name = variable.label || variable.key;
  const emptyText = {
    idle: null,
    loading: <Spin size="small" />,
    done: 'No values in this time range',
    failed: 'Couldn’t load the values. Close and open to try again.',
  }[lookup.state];

  return (
    <Select
      size="small"
      allowClear
      showSearch={{ optionFilterProp: 'label' }}
      placeholder={`${name}: all`}
      aria-label={name}
      className="w-56"
      popupMatchSelectWidth={false}
      loading={lookup.state === 'loading'}
      notFoundContent={emptyText}
      value={value}
      onChange={(next: string | undefined) => onChange(next || undefined)}
      onOpenChange={setIsOpen}
      options={options}
    />
  );
};
