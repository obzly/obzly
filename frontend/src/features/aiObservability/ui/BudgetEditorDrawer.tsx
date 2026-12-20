import { Alert, App, Button, Checkbox, Drawer, Input, InputNumber, Segmented, Select } from 'antd';
import React, { useMemo, useState } from 'react';

import type { AiBudget, AiBudgetRequest, BudgetPeriod } from '../../../entity/aiUsage';
import type { NotificationChannel } from '../../../entity/alerting';
import { getAvailableTimezones } from '../../../shared/time';
import { SCOPE_OPTIONS, emptyBudgetRequest, toBudgetRequest } from '../lib/budgets';
import { FieldLabel } from './bits';

interface Props {
  budget: AiBudget | null;
  channels: NotificationChannel[];
  onClose: () => void;
  onSave: (request: AiBudgetRequest) => Promise<void>;
}

const fieldLabel = (text: string) => <FieldLabel text={text} />;

const LEGEND = 'mb-1 text-[13px] font-medium text-gray-700 dark:text-gray-200';

const splitThresholds = (
  thresholds: number[],
): { warn: number | null; critical: number | null } => {
  const below = thresholds.filter((t) => t < 100);
  const atOrAbove = thresholds.filter((t) => t >= 100);
  return {
    warn: below.length ? Math.min(...below) : null,
    critical: atOrAbove.length ? Math.min(...atOrAbove) : null,
  };
};

export const BudgetEditorDrawer = ({
  budget,
  channels,
  onClose,
  onSave,
}: Props): React.JSX.Element => {
  const { modal } = App.useApp();
  // A channel deleted since the budget was saved is dropped, or saving would fail.
  const initial = useMemo(() => {
    const request = budget ? toBudgetRequest(budget) : emptyBudgetRequest();
    return {
      ...request,
      channelIds: request.channelIds.filter((id) => channels.some((c) => c.id === id)),
    };
  }, [budget, channels]);

  const [draft, setDraft] = useState<AiBudgetRequest>(initial);
  const [warn, setWarn] = useState<number | null>(splitThresholds(initial.thresholds).warn);
  const [critical, setCritical] = useState<number | null>(
    splitThresholds(initial.thresholds).critical,
  );
  const [isSaving, setIsSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const set = (patch: Partial<AiBudgetRequest>) => setDraft((prev) => ({ ...prev, ...patch }));

  const thresholds = [warn, critical].filter((t): t is number => t !== null && t > 0);
  const isDirty = JSON.stringify({ ...draft, thresholds }) !== JSON.stringify(initial);

  const close = () => {
    if (!isDirty) {
      onClose();
      return;
    }
    modal.confirm({
      title: 'Discard changes?',
      content: 'The budget has unsaved changes.',
      okText: 'Discard',
      okButtonProps: { danger: true },
      cancelText: 'Keep editing',
      onOk: onClose,
    });
  };

  const save = async () => {
    setIsSaving(true);
    setError(null);
    try {
      await onSave({
        ...draft,
        name: draft.name.trim(),
        scopeValue:
          draft.scope === 'user' || draft.scope === 'model' ? draft.scopeValue.trim() : '',
        thresholds,
      });
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : 'Failed to save budget');
    } finally {
      setIsSaving(false);
    }
  };

  const timeZones = useMemo(() => {
    const zones = getAvailableTimezones();
    return (zones.includes('UTC') ? zones : ['UTC', ...zones]).map((zone) => ({
      value: zone,
      label: zone,
    }));
  }, []);
  const needsValue = draft.scope === 'user' || draft.scope === 'model';
  const canSave =
    !!draft.name.trim() &&
    draft.amountUsd > 0 &&
    thresholds.length > 0 &&
    (draft.includeClaudeCode || draft.includeLlmApps) &&
    (!needsValue || !!draft.scopeValue.trim());

  return (
    <Drawer
      open
      width={520}
      title={budget ? `Edit ${budget.name}` : 'New budget'}
      onClose={close}
      extra={
        <Button
          type="primary"
          onClick={save}
          loading={isSaving}
          disabled={!canSave}
          className="border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700"
        >
          Save budget
        </Button>
      }
    >
      <div className="flex flex-col gap-4">
        {error && <Alert type="error" showIcon title={error} />}
        <div>
          {fieldLabel('Name')}
          <Input
            value={draft.name}
            maxLength={200}
            placeholder="Daily per engineer"
            onChange={(e) => set({ name: e.target.value })}
          />
        </div>
        <div className="grid grid-cols-2 gap-3">
          <div>
            {fieldLabel('Amount (USD)')}
            <InputNumber
              className="!w-full"
              min={0.01}
              value={draft.amountUsd}
              onChange={(value) => set({ amountUsd: value ?? 0 })}
            />
          </div>
          <div>
            {fieldLabel('Time zone')}
            <Select
              className="!w-full"
              showSearch
              value={draft.timeZone}
              onChange={(timeZone) => set({ timeZone })}
              options={timeZones}
            />
          </div>
        </div>
        <div>
          {fieldLabel('Period')}
          <Segmented<BudgetPeriod>
            value={draft.period}
            onChange={(period) => set({ period })}
            options={[
              { value: 'day', label: 'Day' },
              { value: 'week', label: 'Week (from Monday)' },
              { value: 'month', label: 'Month' },
            ]}
          />
        </div>
        <fieldset>
          <legend className={LEGEND}>Applies to</legend>
          <div className="grid grid-cols-[repeat(auto-fit,minmax(140px,1fr))] gap-2">
            {SCOPE_OPTIONS.map((option) => {
              const selected = draft.scope === option.value;
              return (
                <button
                  key={option.value}
                  type="button"
                  aria-pressed={selected}
                  onClick={() => set({ scope: option.value })}
                  className={`flex cursor-pointer flex-col gap-0.5 rounded-[10px] border p-2.5 text-left ${
                    selected
                      ? 'border-[var(--v2-accent)] bg-[var(--v2-ok-soft)]'
                      : 'border-gray-200 bg-white hover:border-gray-300 dark:border-gray-700 dark:bg-gray-800 dark:hover:border-gray-600'
                  }`}
                >
                  <span className="text-[13px] font-semibold text-gray-900 dark:text-gray-50">
                    {option.label}
                  </span>
                  <span className="text-[11.5px] text-gray-500 dark:text-gray-400">
                    {option.hint}
                  </span>
                </button>
              );
            })}
          </div>
          {needsValue && (
            <Input
              className="!mt-2"
              value={draft.scopeValue}
              placeholder={draft.scope === 'user' ? 'a.rivera@example.com' : 'claude-opus-4-1'}
              onChange={(e) => set({ scopeValue: e.target.value })}
            />
          )}
        </fieldset>
        <fieldset>
          <legend className={LEGEND}>Counts</legend>
          <div className="flex flex-wrap gap-4">
            <Checkbox
              checked={draft.includeClaudeCode}
              onChange={(e) => set({ includeClaudeCode: e.target.checked })}
            >
              Claude Code
            </Checkbox>
            <Checkbox
              checked={draft.includeLlmApps}
              onChange={(e) => set({ includeLlmApps: e.target.checked })}
            >
              LLM apps (models with a price)
            </Checkbox>
          </div>
        </fieldset>
        <div className="grid grid-cols-2 gap-3">
          <div>
            {fieldLabel('Warn at (%)')}
            <InputNumber
              className="!w-full"
              min={1}
              max={99}
              value={warn}
              placeholder="none"
              onChange={(value) => setWarn(value ?? null)}
            />
          </div>
          <div>
            {fieldLabel('Critical at (%)')}
            <InputNumber
              className="!w-full"
              min={100}
              max={1000}
              value={critical}
              placeholder="none"
              onChange={(value) => setCritical(value ?? null)}
            />
          </div>
        </div>
        <fieldset>
          <legend className={LEGEND}>Also alert</legend>
          <div className="flex flex-col gap-1">
            <Checkbox
              checked={draft.alertOnForecast}
              onChange={(e) => set({ alertOnForecast: e.target.checked })}
            >
              When the forecast passes the amount, before the period ends
            </Checkbox>
            <Checkbox
              checked={draft.alertOnAnomaly}
              onChange={(e) => set({ alertOnAnomaly: e.target.checked })}
            >
              On a day that spends over 3&times; the usual (median of the last 14 days)
            </Checkbox>
          </div>
        </fieldset>
        <div>
          {fieldLabel('Notify')}
          <Select
            mode="multiple"
            className="!w-full"
            value={draft.channelIds}
            onChange={(channelIds) => set({ channelIds })}
            placeholder={
              channels.length === 0 ? 'No shared channels yet (Obzly settings)' : 'Channels'
            }
            options={channels.map((c) => ({ value: c.id, label: `${c.name} (${c.kind})` }))}
          />
        </div>
        <p className="m-0 border-t border-gray-200 pt-3 text-xs text-gray-500 dark:border-gray-700 dark:text-gray-400">
          Each threshold notifies once per period
          {draft.scope === 'each_user'
            ? ' per user'
            : draft.scope === 'each_model'
              ? ' per model'
              : ''}
          , and resolves when the period resets. The rule appears in Alerts with a Budget tag.
          Budgets alert; they can&apos;t stop Claude Code or an app from spending.
        </p>
      </div>
    </Drawer>
  );
};
