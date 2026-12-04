import { ExportOutlined, LoadingOutlined } from '@ant-design/icons';
import { Alert, Drawer, Spin, Table, Tooltip } from 'antd';
import type { ColumnsType } from 'antd/es/table';
import { type JSX, useEffect, useState } from 'react';

import { IS_CONTROL_PLANE, getCurrentSiteId } from '../../../../constants';
import {
  type IngestionRefusal,
  type RefusalDetail,
  type RefusedSample,
  type RefusedSourceDetail,
  projectApi,
} from '../../../../entity/projects';
import { Pill } from '../ProjectPageShell';
import { formatAgo, recordNoun, refusalLabel } from './ingestionStatusFormat';
import { REFUSAL_HELP, logsAroundLink, sampleMessage, sampleTime } from './refusalDetail';

interface Props {
  projectId: string;
  refusal: IngestionRefusal;
  now: number;
  onClose: () => void;
}

const sourceLocation = (source: RefusedSourceDetail): string => {
  const { cluster, namespace, workloadKind, host, serviceName } = source.location;
  return [cluster, namespace, workloadKind && source.name !== serviceName ? workloadKind : '', host]
    .filter(Boolean)
    .join(' · ');
};

/**
 * One refusal reason: what it means and how to stop it, who sent the refused records, and
 * samples of the newest ones with a link to what their source logged around them.
 */
export const IngestionRefusalDrawer = ({
  projectId,
  refusal,
  now,
  onClose,
}: Props): JSX.Element => {
  const [detail, setDetail] = useState<RefusalDetail>();
  const [error, setError] = useState<string>();

  useEffect(() => {
    let cancelled = false;
    projectApi
      .getRefusalDetail(projectId, refusal.signal, refusal.reason)
      .then((loaded) => !cancelled && setDetail(loaded))
      .catch((reason: Error) => !cancelled && setError(reason.message));
    return () => {
      cancelled = true;
    };
  }, [projectId, refusal.signal, refusal.reason]);

  const help = REFUSAL_HELP[refusal.reason];
  const siteId = IS_CONTROL_PLANE ? getCurrentSiteId() : undefined;
  const noun = recordNoun(refusal.signal);

  const columns: ColumnsType<RefusedSourceDetail> = [
    {
      title: 'Source',
      key: 'name',
      render: (_, source) => (
        <span className="min-w-0">
          <strong className="block truncate font-semibold text-gray-900 dark:text-gray-50">
            {source.name}
          </strong>
          <span className="block truncate text-xs text-gray-500 dark:text-gray-400">
            {sourceLocation(source) || 'Location unknown'}
          </span>
        </span>
      ),
    },
    {
      title: noun.charAt(0).toUpperCase() + noun.slice(1),
      key: 'count',
      align: 'right',
      width: 120,
      sorter: (a, b) => a.count - b.count,
      defaultSortOrder: 'descend',
      render: (_, source) => <span className="tabular-nums">{source.count.toLocaleString()}</span>,
    },
    {
      title: 'Last',
      key: 'lastAt',
      width: 110,
      render: (_, source) => (
        <Tooltip title={new Date(source.lastAt).toLocaleString()}>
          <span className="whitespace-nowrap">{formatAgo(source.lastAt, now)}</span>
        </Tooltip>
      ),
    },
  ];

  const samples = (source: RefusedSourceDetail) => (
    <ul className="m-0 flex list-none flex-col gap-2 p-0">
      {source.samples.map((sample: RefusedSample) => {
        const link = logsAroundLink(sample, source, projectId, siteId);
        return (
          <li
            key={`${sample.receivedAt}-${sample.messageBytes}-${sample.blank ?? ''}`}
            className="flex flex-col gap-1 rounded-lg border border-gray-200 px-3 py-2 dark:border-gray-700"
          >
            <span className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
              <span className="text-gray-700 tabular-nums dark:text-gray-200">
                {new Date(sampleTime(sample)).toLocaleString()}
              </span>
              {sample.level && (
                <span className="text-gray-500 dark:text-gray-400">{sample.level}</span>
              )}
              <span className="font-mono text-gray-900 dark:text-gray-50">
                {sampleMessage(sample)}
              </span>
              {link && (
                <a
                  href={link}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="ml-auto inline-flex items-center gap-1 text-emerald-600 dark:text-emerald-400"
                >
                  Logs around it <ExportOutlined />
                </a>
              )}
            </span>
            {sample.fields && Object.keys(sample.fields).length > 0 && (
              <span className="flex flex-wrap gap-1">
                {Object.entries(sample.fields).map(([name, value]) => (
                  <span
                    key={name}
                    className="max-w-full truncate rounded bg-gray-100 px-1.5 py-0.5 font-mono text-[11px] text-gray-700 dark:bg-gray-800 dark:text-gray-300"
                    title={`${name}=${value}`}
                  >
                    {name}={value}
                  </span>
                ))}
              </span>
            )}
          </li>
        );
      })}
      {source.samples.length === 0 && (
        <li className="text-xs text-gray-500 dark:text-gray-400">No samples kept.</li>
      )}
    </ul>
  );

  const unattributed = detail ? Math.max(0, detail.count - detail.attributed) : 0;

  return (
    <Drawer
      open
      onClose={onClose}
      size={Math.min(900, Math.round(window.innerWidth * 0.94))}
      title={`Refused: ${refusalLabel(refusal.reason)}`}
    >
      <div className="flex flex-col gap-4">
        <div className="flex flex-wrap items-center gap-3 text-sm">
          <span className="text-gray-900 tabular-nums dark:text-gray-50">
            {refusal.count.toLocaleString()} {noun} in the last {detail?.windowHours ?? 24} h
          </span>
          <Pill tone={refusal.retried ? 'warn' : 'bad'}>
            {refusal.retried ? 'sender retries' : 'dropped by sender'}
          </Pill>
          <span className="text-xs text-gray-500 dark:text-gray-400">
            last {formatAgo(refusal.lastAt, now)} · <code>{refusal.reason}</code>
          </span>
        </div>

        {help && (
          <div className="flex flex-col gap-1 rounded-xl bg-gray-50 px-4 py-3 text-sm dark:bg-gray-900/40">
            <span>{help.what}</span>
            {help.fix && (
              <span className="text-gray-600 dark:text-gray-300">
                <b className="font-semibold">To fix:</b> {help.fix}
              </span>
            )}
          </div>
        )}

        {error && <Alert type="error" showIcon message={error} />}
        {!detail && !error && (
          <div className="flex justify-center py-8">
            <Spin indicator={<LoadingOutlined spin />} />
          </div>
        )}
        {detail && detail.sources.length === 0 && (
          <p className="m-0 text-sm text-gray-600 dark:text-gray-300">
            No source or sample is kept for these: a receiver refuses them as whole requests, before
            reading the records in them (or they came before sources were recorded).
          </p>
        )}
        {detail && detail.sources.length > 0 && (
          <>
            <div className="overflow-x-auto">
              <Table<RefusedSourceDetail>
                size="small"
                rowKey="id"
                columns={columns}
                dataSource={detail.sources}
                pagination={false}
                expandable={{
                  expandedRowRender: samples,
                  defaultExpandedRowKeys: [detail.sources[0].id],
                  rowExpandable: (source) => source.samples.length > 0,
                }}
              />
            </div>
            <p className="m-0 text-xs text-gray-500 dark:text-gray-400">
              Expand a source for samples of its newest refused {noun}: when, the level, the message
              (or what a blank one was made of) and its fields.
              {unattributed > 0 &&
                ` ${unattributed.toLocaleString()} of ${detail.count.toLocaleString()} have no source: whole requests were refused, or they came before sources were recorded.`}
            </p>
          </>
        )}
      </div>
    </Drawer>
  );
};
