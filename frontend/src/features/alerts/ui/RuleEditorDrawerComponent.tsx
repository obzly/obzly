import {
  Alert,
  App,
  Button,
  Checkbox,
  Drawer,
  Input,
  InputNumber,
  Segmented,
  Select,
  Table,
} from 'antd';
import { useEffect, useState } from 'react';

import {
  type AlertRule,
  type Comparison,
  type NotificationChannel,
  type PreviewSeries,
  type RuleRequest,
  type RuleSource,
  alertingApi,
} from '../../../entity/alerting';
import { type QueryNode, type QueryableField, queryApi } from '../../../entity/query';
import { QueryBuilderComponent } from '../../query';
import { SEVERITIES } from '../lib/messageTemplates';
import { Pill } from './bits';
import { LabelTags } from './labels';
import { errorMessage, isWaitingForHistory, managedRuleInfo } from './lib';

interface Props {
  projectId: string;
  rule: AlertRule | null;
  /** A new rule's starting values (e.g. from Logs › Chart › Create alert). */
  draft?: Partial<RuleRequest> | null;
  channels: NotificationChannel[];
  canEdit: boolean;
  onClose: () => void;
  onSaved: (rule: AlertRule) => void;
}

const COMPARISONS: Comparison[] = ['>', '>=', '<', '<=', '==', '!='];
const TRACE_METRICS = [
  'count',
  'error_count',
  'avg_duration_ms',
  'p50_duration_ms',
  'p95_duration_ms',
  'p99_duration_ms',
];
const TRACE_GROUPS = ['', 'service_name', 'name', 'status_code', 'kind'];

const emptyRule: RuleRequest = {
  name: '',
  enabled: true,
  source: 'metrics',
  query: { promql: '' },
  comparison: '>',
  threshold: 0,
  windowSeconds: 300,
  intervalSeconds: 60,
  forSeconds: 0,
  repeatSeconds: 4 * 3600,
  labels: {},
  summary: '',
  channelIds: [],
  severity: 'medium',
  description: '',
  groupAlerts: true,
};

const fieldLabel = (text: string, help?: string) => (
  <div className="mb-1">
    <span className="text-[13px] font-medium text-gray-700 dark:text-gray-200">{text}</span>
    {help && <div className="text-xs text-gray-500 dark:text-gray-400">{help}</div>}
  </div>
);

const SOURCES: { value: RuleSource; label: string }[] = [
  { value: 'metrics', label: 'Metrics (PromQL)' },
  { value: 'logs', label: 'Logs (count)' },
  { value: 'log_patterns', label: 'Log patterns (new or spiking)' },
  { value: 'logs_sql', label: 'Logs SQL' },
  { value: 'traces', label: 'Traces' },
];

const BASELINES = [
  { value: 3600, label: 'hour before' },
  { value: 6 * 3600, label: '6 hours before' },
  { value: 86400, label: 'day before' },
  { value: 7 * 86400, label: 'week before' },
];

// Groups of fields are split by a hairline, like the v2 drawer.
const DIVIDER = 'border-t border-gray-200 pt-4 dark:border-gray-700';

// A new log patterns rule watches error logs.
const ERROR_LOGS: QueryNode = {
  type: 'condition',
  condition: { field: 'level', operator: 'equals', value: 'error' },
};

export const RuleEditorDrawerComponent = ({
  projectId,
  rule,
  draft: initialDraft,
  channels,
  canEdit,
  onClose,
  onSaved,
}: Props) => {
  const { message } = App.useApp();
  const [draft, setDraft] = useState<RuleRequest>(
    rule
      ? {
          ...emptyRule,
          ...rule,
        }
      : { ...emptyRule, ...initialDraft },
  );
  const [fields, setFields] = useState<QueryableField[]>([]);
  const [preview, setPreview] = useState<PreviewSeries[] | null>(null);
  // Too little history to preview yet, which is no failure.
  const [isPreviewWaiting, setIsPreviewWaiting] = useState(false);
  const [isPreviewing, setIsPreviewing] = useState(false);
  const [isSaving, setIsSaving] = useState(false);
  const [labelsText, setLabelsText] = useState(
    Object.entries(draft.labels)
      .map(([k, v]) => `${k}=${v}`)
      .join(', '),
  );

  const set = (changes: Partial<RuleRequest>) => setDraft((prev) => ({ ...prev, ...changes }));
  const setQuery = (changes: Partial<RuleRequest['query']>) =>
    setDraft((prev) => ({ ...prev, query: { ...prev.query, ...changes } }));

  const parsedLabels = (): Record<string, string> => {
    const labels: Record<string, string> = {};
    for (const pair of labelsText.split(',')) {
      const [key, ...rest] = pair.split('=');
      if (key.trim()) {
        labels[key.trim()] = rest.join('=').trim();
      }
    }
    return labels;
  };

  const request = (): RuleRequest => ({ ...draft, labels: parsedLabels() });

  const runPreview = async () => {
    setIsPreviewing(true);
    setIsPreviewWaiting(false);
    try {
      setPreview(await alertingApi.previewRule(projectId, request()));
    } catch (error: unknown) {
      setPreview(null);
      const text = errorMessage(error, 'Preview failed');
      if (isWaitingForHistory(text)) setIsPreviewWaiting(true);
      else message.error(text);
    } finally {
      setIsPreviewing(false);
    }
  };

  const save = async () => {
    setIsSaving(true);
    try {
      const saved = rule
        ? await alertingApi.updateRule(projectId, rule.id, request())
        : await alertingApi.createRule(projectId, request());
      message.success(rule ? 'Rule updated' : 'Rule created');
      onSaved(saved);
    } catch (error: unknown) {
      message.error(errorMessage(error, 'Failed to save rule'));
    } finally {
      setIsSaving(false);
    }
  };

  useEffect(() => {
    if (draft.source === 'logs' && fields.length === 0) {
      queryApi
        .getQueryableFields(projectId)
        .then((response) => setFields(response.fields))
        .catch(() => setFields([]));
    }
  }, [draft.source]);

  const changeSource = (source: RuleSource) => {
    setPreview(null);
    setIsPreviewWaiting(false);
    set({
      source,
      query:
        source === 'metrics'
          ? { promql: '' }
          : source === 'logs'
            ? {}
            : source === 'log_patterns'
              ? { logs: ERROR_LOGS, baselineSeconds: 86400, minCount: 5 }
              : source === 'logs_sql'
                ? { sql: '' }
                : { metric: 'error_count' },
      // A pattern rule's value is its rate over the baseline's: new
      // patterns, and ones that tripled.
      ...(source === 'log_patterns' ? { comparison: '>=' as const, threshold: 3 } : {}),
    });
  };

  return (
    <Drawer
      open
      width={720}
      title={rule ? (canEdit ? `Edit ${rule.name}` : rule.name) : 'New alert rule'}
      onClose={onClose}
      extra={
        canEdit && (
          <Button
            type="primary"
            onClick={save}
            loading={isSaving}
            disabled={!draft.name.trim()}
            className="border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700"
          >
            Save
          </Button>
        )
      }
    >
      <fieldset disabled={!canEdit} className="flex min-w-0 flex-col gap-4">
        {rule?.managedBy && <Alert type="info" showIcon title={managedRuleInfo(rule)?.tip} />}
        <div>
          {fieldLabel('Name')}
          <Input
            value={draft.name}
            placeholder="e.g. Checkout error rate"
            onChange={(e) => set({ name: e.target.value })}
          />
        </div>
        <div>
          {fieldLabel('Data')}
          <Segmented
            className="max-w-full flex-wrap"
            value={draft.source}
            disabled={!canEdit}
            onChange={(value) => changeSource(value as RuleSource)}
            options={SOURCES}
          />
        </div>

        {draft.source === 'metrics' && (
          <div>
            {fieldLabel(
              'PromQL',
              'An instant query; every series it returns is checked, e.g. sum by (service) (rate(http_errors_total[5m]))',
            )}
            <Input.TextArea
              rows={3}
              className="font-mono !text-[12.5px]"
              value={draft.query.promql}
              onChange={(e) => setQuery({ promql: e.target.value })}
            />
          </div>
        )}

        {draft.source === 'logs' && (
          <>
            <div>
              {fieldLabel('Logs to count', 'Leave empty to count every log')}
              <QueryBuilderComponent
                fields={fields}
                query={(draft.query.logs as QueryNode | undefined) ?? null}
                onChange={(logs) => setQuery({ logs: logs ?? undefined })}
              />
            </div>
            <div>
              {fieldLabel('Per field (optional)', 'One alert per value, e.g. service_name')}
              <Input
                value={draft.query.groupBy}
                onChange={(e) => setQuery({ groupBy: e.target.value })}
                style={{ width: 260 }}
              />
            </div>
          </>
        )}

        {draft.source === 'logs_sql' && (
          <div>
            {fieldLabel(
              'SQL',
              "One row per series: label columns and a number (the column named value, else the last number). Runs over the window below; with a time column only each series' latest row counts.",
            )}
            <Input.TextArea
              rows={5}
              className="font-mono !text-[12.5px]"
              aria-label="SQL"
              placeholder="SELECT json_extract_string(fields, '$.service_name') AS service, count(*) AS value FROM logs WHERE lower(level) = 'error' GROUP BY 1"
              value={draft.query.sql}
              onChange={(e) => setQuery({ sql: e.target.value })}
            />
          </div>
        )}

        {draft.source === 'log_patterns' && (
          <>
            <div className="text-xs text-gray-500 dark:text-gray-400">
              One alert per message pattern that is new (not seen in the baseline) or whose rate
              rose to at least the threshold times the baseline&apos;s - e.g. 3 fires when a pattern
              triples.
            </div>
            <div>
              {fieldLabel('Logs to watch', 'Usually errors; leave empty to watch every log')}
              <QueryBuilderComponent
                fields={fields}
                query={(draft.query.logs as QueryNode | undefined) ?? null}
                onChange={(logs) => setQuery({ logs: logs ?? undefined })}
              />
            </div>
            <div className="flex flex-wrap gap-3">
              <div>
                {fieldLabel('Compared with the', 'The time just before the window')}
                <Segmented
                  className="max-w-full flex-wrap"
                  value={draft.query.baselineSeconds ?? 86400}
                  disabled={!canEdit}
                  onChange={(baselineSeconds) => setQuery({ baselineSeconds })}
                  options={BASELINES}
                />
              </div>
              <div>
                {fieldLabel('At least (logs)', 'Ignore patterns with fewer logs in the window')}
                <InputNumber
                  value={draft.query.minCount ?? 5}
                  min={1}
                  onChange={(minCount) => setQuery({ minCount: minCount ?? 5 })}
                />
              </div>
            </div>
          </>
        )}

        {draft.source === 'traces' && (
          <div className="grid grid-cols-2 gap-3">
            <div>
              {fieldLabel('Measure')}
              <Select
                value={draft.query.metric}
                onChange={(metric) => setQuery({ metric })}
                style={{ width: '100%' }}
                options={TRACE_METRICS.map((m) => ({ value: m, label: m }))}
              />
            </div>
            <div>
              {fieldLabel('Per (optional)')}
              <Select
                value={draft.query.groupBy ?? ''}
                onChange={(groupBy) => setQuery({ groupBy })}
                style={{ width: '100%' }}
                options={TRACE_GROUPS.map((g) => ({ value: g, label: g || 'nothing' }))}
              />
            </div>
            <div>
              {fieldLabel('Service (optional)')}
              <Input
                value={draft.query.serviceName}
                onChange={(e) => setQuery({ serviceName: e.target.value })}
              />
            </div>
            <div>
              {fieldLabel('Operation (optional)')}
              <Input
                value={draft.query.operationName}
                onChange={(e) => setQuery({ operationName: e.target.value })}
              />
            </div>
            <Checkbox
              checked={draft.query.rootSpansOnly}
              onChange={(e) => setQuery({ rootSpansOnly: e.target.checked })}
            >
              Requests only (root spans)
            </Checkbox>
          </div>
        )}

        <div className={`flex flex-wrap items-end gap-3 ${DIVIDER}`}>
          <div>
            {fieldLabel('Fire when value')}
            <Segmented
              className="font-mono"
              value={draft.comparison}
              disabled={!canEdit}
              onChange={(comparison) => set({ comparison })}
              options={COMPARISONS.map((c) => ({ value: c, label: c }))}
            />
          </div>
          <div>
            {fieldLabel('Threshold')}
            <InputNumber
              value={draft.threshold}
              onChange={(threshold) => set({ threshold: threshold ?? 0 })}
            />
          </div>
          {draft.source !== 'metrics' && (
            <div>
              {fieldLabel('Over the last (s)')}
              <InputNumber
                value={draft.windowSeconds}
                min={60}
                max={86400}
                onChange={(windowSeconds) => set({ windowSeconds: windowSeconds ?? 300 })}
              />
            </div>
          )}
          <Button onClick={runPreview} loading={isPreviewing}>
            Preview
          </Button>
        </div>
        {isPreviewWaiting && (
          <Alert
            type="info"
            showIcon
            title="Waiting for more log history"
            description="There are not enough earlier logs yet to tell which patterns are new or spiking. You can save the rule now: it starts to check once there are."
          />
        )}
        {preview && (
          <Table
            size="small"
            rowKey={(series) => JSON.stringify(series.labels)}
            dataSource={preview}
            pagination={{ pageSize: 10, hideOnSinglePage: true }}
            locale={{ emptyText: 'The query returns nothing right now' }}
            columns={[
              {
                title: 'Series',
                render: (_, series) => <LabelTags labels={series.labels} />,
              },
              {
                title: 'Value',
                width: 120,
                render: (_, series) => (
                  <span className="font-mono">{Number(series.value.toPrecision(6))}</span>
                ),
              },
              {
                title: '',
                width: 90,
                render: (_, series) =>
                  series.firing ? <Pill tone="bad">would fire</Pill> : <Pill tone="ok">ok</Pill>,
              },
            ]}
          />
        )}

        <div className={`grid grid-cols-1 gap-3 sm:grid-cols-3 ${DIVIDER}`}>
          <div>
            {fieldLabel('Check every (s)')}
            <InputNumber
              value={draft.intervalSeconds}
              min={15}
              max={86400}
              onChange={(intervalSeconds) => set({ intervalSeconds: intervalSeconds ?? 60 })}
            />
          </div>
          <div>
            {fieldLabel('For (s)', 'How long before it fires')}
            <InputNumber
              value={draft.forSeconds}
              min={0}
              max={86400}
              onChange={(forSeconds) => set({ forSeconds: forSeconds ?? 0 })}
            />
          </div>
          <div>
            {fieldLabel('Remind every (s)', '0: once')}
            <InputNumber
              value={draft.repeatSeconds}
              min={0}
              max={604800}
              onChange={(repeatSeconds) => set({ repeatSeconds: repeatSeconds ?? 0 })}
            />
          </div>
        </div>

        <div className={`flex flex-col gap-4 ${DIVIDER}`}>
          <div>
            {fieldLabel('Severity', 'Sets the emoji, Slack colour and PagerDuty severity')}
            <Select
              value={draft.severity}
              onChange={(severity) => set({ severity })}
              style={{ width: 180 }}
              aria-label="Severity"
              options={SEVERITIES}
            />
          </div>
          <div>
            {fieldLabel('Notify')}
            <Select
              mode="multiple"
              value={draft.channelIds}
              onChange={(channelIds) => set({ channelIds })}
              style={{ width: '100%' }}
              placeholder={channels.length === 0 ? 'Add a channel in the Channels tab' : 'Channels'}
              options={channels.map((c) => ({ value: c.id, label: `${c.name} (${c.kind})` }))}
            />
            <Checkbox
              className="!mt-2"
              checked={draft.groupAlerts ?? true}
              onChange={(e) => set({ groupAlerts: e.target.checked })}
            >
              Send alerts that fire together as one message
            </Checkbox>
            <div className="text-xs text-gray-500 dark:text-gray-400">
              Email and Slack. PagerDuty and webhooks without a custom body always get one per alert
            </div>
          </div>
          <div>
            {fieldLabel('Summary', 'Included in every notification')}
            <Input.TextArea
              rows={2}
              value={draft.summary}
              onChange={(e) => set({ summary: e.target.value })}
            />
          </div>
          <div>
            {fieldLabel(
              'Description / runbook',
              'What to check or do; in message templates as {{.Rule.Description}}',
            )}
            <Input.TextArea
              rows={3}
              maxLength={4000}
              value={draft.description}
              onChange={(e) => set({ description: e.target.value })}
            />
          </div>
          <div>
            {fieldLabel('Labels', 'Added to every alert, e.g. severity=page, team=core')}
            <Input
              className="font-mono"
              value={labelsText}
              onChange={(e) => setLabelsText(e.target.value)}
            />
          </div>
        </div>
      </fieldset>
    </Drawer>
  );
};
