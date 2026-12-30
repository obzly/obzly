import { Alert, App, Button, Modal } from 'antd';
import React, { useEffect, useState } from 'react';

import { type LogSampleRule, type LogSampleStats, projectApi } from '../../../entity/projects';
import { isWidePattern } from '../../../entity/query';
import {
  KEEP_CHOICES,
  formatBytes,
  formatCount,
  samplingPreview,
  savingDaysText,
  withSampleRule,
} from '../lib/logInsights';
import { ruleInEffect, sentPerDay, sourceLabel, statsOf, withRuleRate } from '../lib/samplingRules';
import { saveSampleRules } from '../lib/saveSampleRules';
import { SegmentedControl } from './LogsViewTabs';

export const ONLY_ADMINS_SAMPLE = 'Only project admins can add sampling rules';

/** What ingest keeps whatever the rules say. */
export const ALWAYS_KEPT =
  'Lines with a status of 500 or more, or with panic, fatal, traceback or exception, are always kept.';

export interface SamplingTarget {
  hash: string;
  /** hash, then the pattern's hashes in earlier versions. */
  hashes?: string[];
  patternText: string;
  /** The rule's service: a name, a workload or '' for any. */
  service: string;
  level: string;
  /** Lines stored per day today, for the preview; null when unknown. */
  perDay: number | null;
  /** What perDay was counted over, after "Estimated from"; by default the last 24 hours. */
  basis?: string;
}

interface Props {
  projectId: string;
  target: SamplingTarget;
  /** Rough stored bytes per line (0: unknown). */
  bytesPerLine: number;
  /** How long logs are kept; undefined when unknown, 0 for ever. */
  retentionDays?: number;
  initialKeep: number;
  /** The rule to change instead of adding one. */
  editing?: LogSampleRule;
  onClose: () => void;
  onSaved: () => void;
}

const percent = (rate: number) => Math.round(rate * 1000) / 10;

/**
 * A log sampling rule for one pattern of one service and level, added to the
 * project's Retention & sampling settings (first, so it wins over broader rules).
 */
export const SamplingRuleModalComponent = ({
  projectId,
  target,
  bytesPerLine,
  retentionDays,
  initialKeep,
  editing,
  onClose,
  onSaved,
}: Props): React.JSX.Element => {
  const { message } = App.useApp();
  const [keep, setKeep] = useState(initialKeep);
  const [isSaving, setIsSaving] = useState(false);
  const [saved, setSaved] = useState<{ rules: LogSampleRule[]; stats?: LogSampleStats[] | null }>();

  useEffect(() => {
    projectApi
      .getRetentionPolicies(projectId)
      .then((policies) => {
        const logs = policies.find((p) => p.signal === 'logs');
        setSaved({ rules: logs?.sampleRules ?? [], stats: logs?.sampleStats });
      })
      // Only the preview and the warning need them.
      .catch(() => setSaved(undefined));
  }, [projectId]);

  const save = async () => {
    setIsSaving(true);
    try {
      await saveSampleRules(projectId, (rules) =>
        editing
          ? withRuleRate(rules, editing, keep / 100)
          : withSampleRule(rules, {
              service: target.service,
              level: target.level,
              pattern: target.hash,
              patternText: target.patternText.slice(0, 500),
              rate: keep / 100,
            }),
      );
      message.success(
        editing ? 'Sampling rule changed' : 'Sampling rule added to Retention & sampling',
      );
      onSaved();
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to save the sampling rule');
    } finally {
      setIsSaving(false);
    }
  };

  const current = saved
    ? ruleInEffect(saved.rules, {
        source: target.service,
        level: target.level,
        hashes: target.hashes ?? [target.hash],
      })
    : null;
  const preview =
    target.perDay === null
      ? null
      : samplingPreview(
          {
            storedPerDay: target.perDay,
            sentPerDay: sentPerDay(
              target.perDay,
              current,
              current ? statsOf(saved?.stats, current) : undefined,
            ),
          },
          keep,
          bytesPerLine,
          retentionDays,
        );
  const keepsMore = !!current && keep / 100 > current.rate;
  const matched = editing ?? {
    service: target.service,
    level: target.level,
    patternText: target.patternText,
  };
  const choices: number[] = [...KEEP_CHOICES];
  if (!choices.includes(initialKeep)) choices.push(initialKeep);

  return (
    <Modal
      open
      title={editing ? 'Edit sampling rule' : 'Sampling rule'}
      onCancel={onClose}
      footer={
        <span className="flex justify-end gap-2">
          <Button onClick={onClose}>Cancel</Button>
          <Button type="primary" loading={isSaving} onClick={save}>
            {editing ? 'Save rule' : 'Add rule'}
          </Button>
        </span>
      }
    >
      <div className="flex flex-col gap-3">
        <span className="text-xs text-gray-500 dark:text-gray-400">
          {editing ? 'Saved in' : 'Added to'} Project settings › Retention &amp; sampling › Log
          sampling rules. Applies to new lines only.
        </span>
        <div className="flex flex-col gap-1">
          <span className="text-xs text-gray-500 dark:text-gray-400">Matches</span>
          <span className="max-h-40 overflow-y-auto rounded-lg border border-gray-200 bg-gray-50 px-2.5 py-1.5 font-mono text-xs break-all text-gray-700 dark:border-gray-700 dark:bg-gray-900/60 dark:text-gray-200">
            service = {sourceLabel(matched.service)} · level = {matched.level || 'any'} · pattern ={' '}
            {matched.patternText || target.hash}
          </span>
        </div>
        {matched.service === '' && (
          <Alert
            type="warning"
            showIcon
            message="This rule covers these lines of every service, not of one only."
          />
        )}
        {isWidePattern(matched.patternText ?? '') && (
          <Alert
            type="warning"
            showIcon
            message={`This pattern has no text of its own, only JSON keys. The rule matches every ${matched.level || 'JSON'} log of ${sourceLabel(matched.service)} with these keys, whatever it says.`}
          />
        )}
        <div className="flex flex-col gap-1">
          <span className="text-xs text-gray-500 dark:text-gray-400">Keep</span>
          <SegmentedControl
            radio
            label="Keep"
            value={keep}
            options={choices.map((k) => ({ value: k, label: k === 0 ? 'Drop' : `${k}%` }))}
            onChange={setKeep}
          />
        </div>
        {keepsMore && (
          <Alert
            type="warning"
            showIcon
            message={
              editing
                ? `The rule keeps ${percent(current.rate)}% now. Keeping ${keep}% stores more.`
                : `Another rule already keeps only ${percent(current.rate)}% of these lines. This one comes first, so ${keep}% are kept and more is stored.`
            }
          />
        )}
        <div className="grid grid-cols-2 gap-2.5">
          <span className="flex flex-col gap-1 rounded-xl border border-gray-200 p-2.5 dark:border-gray-700">
            <span className="text-xs text-gray-500 dark:text-gray-400">Lines kept per day</span>
            <strong className="text-lg font-semibold text-gray-900 dark:text-gray-50">
              {preview ? formatCount(preview.keptPerDay) : 'n/a'}
            </strong>
          </span>
          <span className="flex flex-col gap-1 rounded-xl border border-gray-200 p-2.5 dark:border-gray-700">
            <span className="text-xs text-gray-500 dark:text-gray-400">
              Stored size saved (rough)
            </span>
            <strong className="text-lg font-semibold text-[var(--v2-green,#10b981)]">
              {preview ? formatBytes(preview.savedBytes) : 'n/a'}
            </strong>
            <span className="text-xs text-gray-500 dark:text-gray-400">
              {savingDaysText(retentionDays)}
            </span>
          </span>
        </div>
        <span className="text-xs text-gray-500 dark:text-gray-400">
          {ALWAYS_KEPT} Estimated from {target.basis ?? 'the last 24 hours'} and a rough stored line
          size. Sampled-out lines are not stored, so searches and charts count only the kept lines.
        </span>
      </div>
    </Modal>
  );
};
