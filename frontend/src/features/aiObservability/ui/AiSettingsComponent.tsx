import { LoadingOutlined } from '@ant-design/icons';
import { Alert, App, Button, Checkbox, Input, InputNumber, Popconfirm, Spin, Switch } from 'antd';
import React, { useEffect, useState } from 'react';

import { type AiSettingsRequest, aiBudgetsApi } from '../../../entity/aiUsage';
import { Card } from '../../../shared/ui/v2';

interface Props {
  projectId: string;
  canManage: boolean;
}

const LABEL = 'mb-1 block text-xs font-medium text-gray-600 dark:text-gray-300';

const DEFAULTS: AiSettingsRequest = {
  captureContent: false,
  contentSamplePercent: 100,
  contentRetentionDays: 7,
  redactContent: true,
  customerAttribute: '',
  featureAttribute: '',
};

export const AiSettingsComponent = ({ projectId, canManage }: Props): React.JSX.Element => {
  const { message } = App.useApp();

  const [draft, setDraft] = useState<AiSettingsRequest>(DEFAULTS);
  const [saved, setSaved] = useState<AiSettingsRequest>(DEFAULTS);
  const [isLoading, setIsLoading] = useState(true);
  const [isSaving, setIsSaving] = useState(false);

  const load = async () => {
    try {
      const settings = await aiBudgetsApi.getSettings(projectId);
      const request: AiSettingsRequest = {
        captureContent: settings.captureContent,
        contentSamplePercent: settings.contentSamplePercent,
        contentRetentionDays: settings.contentRetentionDays,
        redactContent: settings.redactContent,
        customerAttribute: settings.customerAttribute,
        featureAttribute: settings.featureAttribute,
      };
      setDraft(request);
      setSaved(request);
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to load AI settings');
    } finally {
      setIsLoading(false);
    }
  };

  const save = async () => {
    setIsSaving(true);
    try {
      const settings = await aiBudgetsApi.saveSettings(projectId, draft);
      const request = { ...draft, ...settings };
      setDraft(request);
      setSaved(request);
      message.success('AI settings saved');
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to save AI settings');
    } finally {
      setIsSaving(false);
    }
  };

  const deleteContent = async () => {
    try {
      await aiBudgetsApi.deleteContent(projectId);
      message.success('Kept prompts and responses deleted');
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to delete content');
    }
  };

  const set = (patch: Partial<AiSettingsRequest>) => setDraft((prev) => ({ ...prev, ...patch }));

  useEffect(() => {
    setIsLoading(true);
    void load();
  }, [projectId]);

  const isDirty = JSON.stringify(draft) !== JSON.stringify(saved);

  return (
    <Card
      title="Prompts, responses and attribution"
      subtitle="What LLM apps and coding agents may keep, and which span attributes name a call's customer and feature"
      extra={
        canManage && (
          <Button type="primary" disabled={!isDirty} loading={isSaving} onClick={save}>
            Save
          </Button>
        )
      }
      bodyClassName="flex flex-col gap-5"
    >
      {isLoading ? (
        <div className="flex justify-center p-8">
          <Spin indicator={<LoadingOutlined spin />} />
        </div>
      ) : (
        <>
          <fieldset className="flex flex-col gap-3" disabled={!canManage}>
            <label className="flex items-center gap-3">
              <Switch
                checked={draft.captureContent}
                disabled={!canManage}
                onChange={(captureContent) => set({ captureContent })}
                aria-label="Keep prompts and responses"
              />
              <span className="text-sm text-gray-900 dark:text-gray-50">
                Keep prompts and responses
              </span>
            </label>
            <p className="m-0 max-w-[75ch] text-xs text-gray-500 dark:text-gray-400">
              Off: Obzly removes message content from GenAI spans and from Codex and Gemini CLI
              events at ingest, whatever the app sends. On: content is stored apart from spans and
              logs, for project owners and admins only, and every read is audited. Claude Code
              events are kept as Claude Code sends them (prompts only with{' '}
              <code>OTEL_LOG_USER_PROMPTS=1</code>).
            </p>
            {draft.captureContent && (
              <div className="grid max-w-[640px] grid-cols-1 gap-3 sm:grid-cols-2">
                <div>
                  <span className={LABEL}>Keep for (days)</span>
                  <InputNumber
                    className="!w-full"
                    min={1}
                    max={30}
                    value={draft.contentRetentionDays}
                    disabled={!canManage}
                    onChange={(value) => set({ contentRetentionDays: value ?? 7 })}
                  />
                </div>
                <div>
                  <span className={LABEL}>Share of traces kept (%)</span>
                  <InputNumber
                    className="!w-full"
                    min={1}
                    max={100}
                    value={draft.contentSamplePercent}
                    disabled={!canManage}
                    onChange={(value) => set({ contentSamplePercent: value ?? 100 })}
                  />
                </div>
                <Checkbox
                  className="sm:col-span-2"
                  checked={draft.redactContent}
                  disabled={!canManage}
                  onChange={(e) => set({ redactContent: e.target.checked })}
                >
                  Redact emails, phone and card numbers, keys, tokens and passwords before storing
                </Checkbox>
              </div>
            )}
            {draft.captureContent && !draft.redactContent && (
              <Alert
                type="warning"
                showIcon
                title="Without redaction, whatever users and models write is stored as sent, secrets included."
              />
            )}
          </fieldset>

          <fieldset className="grid max-w-[640px] grid-cols-1 gap-3 border-t border-gray-200 pt-4 sm:grid-cols-2 dark:border-gray-700">
            <div>
              <span className={LABEL}>Customer attribute</span>
              <Input
                className="font-mono"
                placeholder="tenant.id"
                value={draft.customerAttribute}
                disabled={!canManage}
                onChange={(e) => set({ customerAttribute: e.target.value })}
              />
            </div>
            <div>
              <span className={LABEL}>Feature attribute</span>
              <Input
                className="font-mono"
                placeholder="app.feature"
                value={draft.featureAttribute}
                disabled={!canManage}
                onChange={(e) => set({ featureAttribute: e.target.value })}
              />
            </div>
            <p className="m-0 text-xs text-gray-500 sm:col-span-2 dark:text-gray-400">
              Span or resource attributes your app sets on LLM calls. LLM apps then groups calls and
              cost by them.
            </p>
          </fieldset>

          {canManage && (
            <div className="border-t border-gray-200 pt-4 dark:border-gray-700">
              <Popconfirm
                title="Delete every kept prompt and response of this project?"
                description="This can't be undone."
                okText="Delete"
                okButtonProps={{ danger: true }}
                onConfirm={deleteContent}
              >
                <Button danger>Delete kept prompts and responses</Button>
              </Popconfirm>
            </div>
          )}
        </>
      )}
    </Card>
  );
};
