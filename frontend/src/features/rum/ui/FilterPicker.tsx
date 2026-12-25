import { CloseOutlined, DownOutlined } from '@ant-design/icons';
import { Button, Popover, Select } from 'antd';
import { type JSX, useEffect, useState } from 'react';

import { type RumFilter, type RumFilterType, type RumQuery, rumApi } from '../../../entity/rum';
import { shorten } from '../lib/format';
import { FILTER_TYPES, filterLabel, valueLabel } from '../lib/ranges';

interface Props {
  projectId: string;
  query: RumQuery;
  onChange: (filter: RumFilter | undefined) => void;
}

/** The values seen in the range, most viewed first; '' (unknown) can't be filtered on. */
const loadValues = async (
  projectId: string,
  query: RumQuery,
  type: RumFilterType,
  signal: AbortSignal,
): Promise<string[]> => {
  const everyone = { app: query.app, range: query.range };
  if (type === 'page') {
    const { pages } = await rumApi.pages(projectId, everyone, signal);
    return (pages ?? []).map((row) => row.page);
  }
  const overview = await rumApi.overview(projectId, everyone, signal);
  const values = {
    browser: overview.browsers?.map((row) => row.key),
    device: overview.devices?.map((row) => row.key),
    country: overview.countries?.map((row) => row.key),
    release: overview.releases?.map((row) => row.release),
  }[type];
  return (values ?? []).filter(Boolean);
};

const FilterForm = ({ projectId, query, onChange }: Props): JSX.Element => {
  const [type, setType] = useState<RumFilterType>(query.filter?.type ?? 'page');
  const [values, setValues] = useState<string[] | null>(null);
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    const controller = new AbortController();
    setValues(null);
    setFailed(false);
    loadValues(projectId, query, type, controller.signal)
      .then((loaded) => !controller.signal.aborted && setValues(loaded))
      .catch(() => !controller.signal.aborted && setFailed(true));
    return () => controller.abort();
  }, [projectId, query.app, query.range, type]);

  return (
    <div className="flex w-[min(320px,80vw)] flex-col gap-3">
      <Select
        aria-label="Filter by"
        value={type}
        onChange={setType}
        options={FILTER_TYPES}
        className="w-full"
      />
      <Select
        showSearch={{ optionFilterProp: 'label' }}
        aria-label="Value"
        placeholder="Choose a value"
        className="w-full"
        value={query.filter?.type === type ? query.filter.value : undefined}
        loading={!values && !failed}
        notFoundContent={
          failed ? "Couldn't load the values" : values ? 'Nothing seen in this range' : 'Loading'
        }
        onChange={(value: string) => onChange({ type, value })}
        options={(values ?? []).map((value) => ({ value, label: valueLabel(type, value) }))}
      />
      <span className="text-xs text-gray-500 dark:text-gray-400">
        One filter at a time, on a range up to 24 hours.
      </span>
    </div>
  );
};

export const FilterPicker = (props: Props): JSX.Element => {
  const { query, onChange } = props;
  const [isOpen, setIsOpen] = useState(false);
  const label = query.filter ? filterLabel(query.filter) : 'All visitors';
  return (
    <span className="inline-flex items-center gap-1">
      <Popover
        open={isOpen}
        onOpenChange={setIsOpen}
        trigger="click"
        placement="bottomLeft"
        destroyOnHidden
        content={
          <FilterForm
            {...props}
            onChange={(filter) => {
              onChange(filter);
              setIsOpen(false);
            }}
          />
        }
      >
        <Button title={label} aria-expanded={isOpen}>
          <bdi>{shorten(label, 40)}</bdi>
          <DownOutlined className="!text-xs" />
        </Button>
      </Popover>
      {query.filter && (
        <Button
          type="text"
          icon={<CloseOutlined />}
          aria-label="Clear the filter"
          onClick={() => onChange(undefined)}
        />
      )}
    </span>
  );
};
