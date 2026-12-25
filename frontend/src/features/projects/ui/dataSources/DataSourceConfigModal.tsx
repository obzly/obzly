import { CopyOutlined } from '@ant-design/icons';
import { Alert, Button, Checkbox, Input, Modal, Select } from 'antd';
import React, { useEffect, useState } from 'react';

import { IS_CONTROL_PLANE, getCurrentSiteId } from '../../../../constants';
import { type ApiKey, apiKeyApi } from '../../../../entity/api-keys';
import { ApiKeyScope } from '../../../../entity/api-keys/model/ApiKeyScope';
import { ApiKeyStatus } from '../../../../entity/api-keys/model/ApiKeyStatus';
import { sitesApi } from '../../../../entity/sites';
import { copyToClipboard } from '../../../../shared/lib';
import { CodeHighlighter } from '../../../../shared/ui/CodeHighlighter';
import { isStepUpCancelled, useStepUp } from '../../../../shared/ui/useStepUp';
import { requestScopes, withScope } from '../../lib/apiKeyScopes';
import { DataSourceIcon } from './DataSourceIcon';
import type { DataSourceBuildContext, DataSourceDefinition } from './types';

// On a control plane, telemetry must go to the Site's own public URL, never
// window.origin; remember what was used per Site instead.
const siteEndpointKey = () => `obzly_ingest_endpoint:site:${getCurrentSiteId()}`;

// The control plane's relay for this Site; senders append /v1/logs etc.
const relayEndpoint = () => `${window.origin}/ingest/${getCurrentSiteId()}`;

function initialEndpoint(): string {
  if (!IS_CONTROL_PLANE) return window.origin;
  try {
    return localStorage.getItem(siteEndpointKey()) ?? '';
  } catch {
    return '';
  }
}

interface Props {
  projectId: string;
  definition: DataSourceDefinition;
  onClose: () => void;
  onApiKeyCreated: (apiKey: ApiKey) => void;
  onOpenRealUsers?: () => void;
}

/**
 * Config modal for every Data Sources entry. Creates a dedicated API key by
 * default (a key is shown only once); reusing one means pasting its value,
 * which is verified against the stored hash.
 */
export const DataSourceConfigModal = ({
  projectId,
  definition,
  onClose,
  onApiKeyCreated,
  onOpenRealUsers,
}: Props): React.JSX.Element => {
  const { withStepUp, stepUpModal } = useStepUp();
  const [keyName, setKeyName] = useState(`${definition.name} OTel Collector`);
  const [baseUrl, setBaseUrl] = useState(initialEndpoint);
  const [fieldValues, setFieldValues] = useState<Record<string, string>>(() =>
    Object.fromEntries(definition.fields.map((field) => [field.key, field.defaultValue])),
  );
  const [isGenerating, setIsGenerating] = useState(false);
  const [createdApiKey, setCreatedApiKey] = useState<ApiKey | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [copyingFile, setCopyingFile] = useState<string | null>(null);
  const [existingKeys, setExistingKeys] = useState<ApiKey[]>([]);
  const [selectedKeyId, setSelectedKeyId] = useState<string | undefined>(undefined);
  const [pastedToken, setPastedToken] = useState('');
  const [existingKeyToken, setExistingKeyToken] = useState<string | null>(null);
  const [relayAvailable, setRelayAvailable] = useState(false);
  const [useRelay, setUseRelay] = useState(false);
  const [relayScopeAdded, setRelayScopeAdded] = useState(false);

  useEffect(() => {
    if (!IS_CONTROL_PLANE || !definition.relayable) return;
    let cancelled = false;
    sitesApi
      .listSites()
      .then((sites) => {
        if (cancelled) return;
        const available = sites.some((site) => site.id === getCurrentSiteId() && site.ingestRelay);
        setRelayAvailable(available);
        // A Site that takes relayed telemetry is usually one senders can't reach.
        setUseRelay(available);
      })
      .catch(() => {
        // Without the Site list the modal offers the direct endpoint only.
      });
    return () => {
      cancelled = true;
    };
  }, [definition.relayable]);

  useEffect(() => {
    let cancelled = false;
    apiKeyApi
      .getApiKeys(projectId)
      .then((response) => {
        if (cancelled) return;
        setExistingKeys(response.apiKeys.filter((key) => key.status === ApiKeyStatus.ACTIVE));
      })
      .catch(() => {
        // Optional convenience - without the list the modal just creates a new key.
      });
    return () => {
      cancelled = true;
    };
  }, [projectId]);

  const selectedKey = existingKeys.find((key) => key.id === selectedKeyId);
  const endpoint = useRelay ? relayEndpoint() : baseUrl.trim().replace(/\/$/, '');
  const selectedKeyNeedsRelay =
    useRelay && !!selectedKey && !(selectedKey.scopes ?? []).includes(ApiKeyScope.RELAY);

  const visibleFields = definition.fields.filter(
    ({ showWhen }) => !showWhen || fieldValues[showWhen.key] === showWhen.value,
  );

  const updateField = (key: string, value: string) => {
    setFieldValues((prev) => ({ ...prev, [key]: value }));
  };

  const handleGenerate = async () => {
    if (!selectedKey && !keyName.trim()) {
      setError('Name is required');
      return;
    }
    if (!useRelay && !baseUrl.trim()) {
      setError('Obzly endpoint is required');
      return;
    }
    if (!useRelay && IS_CONTROL_PLANE && baseUrl.trim().replace(/\/$/, '') === window.origin) {
      setError(
        relayAvailable
          ? "That's the control plane's own address. Use the Site's public URL, or send through the control plane."
          : "That's the control plane's address - it doesn't accept telemetry. Use the Site's public URL.",
      );
      return;
    }
    if (IS_CONTROL_PLANE && !useRelay) {
      try {
        localStorage.setItem(siteEndpointKey(), baseUrl.trim());
      } catch {
        /* ignore */
      }
    }
    if (selectedKey && !pastedToken.trim()) {
      setError('Paste the value of the selected API key');
      return;
    }

    for (const field of visibleFields) {
      const value = (fieldValues[field.key] ?? '').trim();
      if (field.required && !value) {
        setError(`${field.label} is required`);
        return;
      }
      const problem = value ? field.validate?.(value) : undefined;
      if (problem) {
        setError(problem);
        return;
      }
    }

    setError(null);
    setIsGenerating(true);
    try {
      if (selectedKey) {
        const token = pastedToken.trim();
        const validation = await apiKeyApi.verifyApiKey(projectId, { token });
        if (!validation.isValid || validation.apiKeyId !== selectedKey.id) {
          setError(`That value is not the key "${selectedKey.name}" - check it and try again.`);
          return;
        }
        if (useRelay && !(validation.scopes ?? []).includes(ApiKeyScope.RELAY)) {
          await withStepUp(
            {
              title: 'Confirm key change',
              action: `adding the relay scope to "${selectedKey.name}"`,
            },
            (mfaCode) =>
              apiKeyApi.updateApiKey(projectId, selectedKey.id, {
                scopes: requestScopes(withScope(validation.scopes, ApiKeyScope.RELAY, true)),
                mfaCode,
              }),
          );
          setRelayScopeAdded(true);
        }
        setExistingKeyToken(token);
        return;
      }

      const newApiKey = await withStepUp(
        {
          title: 'Confirm new API key',
          action: `creating the API key "${keyName.trim()}"`,
          confirmText: 'Create API key',
        },
        (mfaCode) =>
          apiKeyApi.createApiKey(projectId, {
            name: keyName.trim(),
            ...(useRelay ? { scopes: [ApiKeyScope.RELAY] } : {}),
            mfaCode,
          }),
      );
      setCreatedApiKey(newApiKey);
      onApiKeyCreated(newApiKey);
    } catch (e) {
      if (!isStepUpCancelled(e)) setError((e as Error).message);
    } finally {
      setIsGenerating(false);
    }
  };

  const apiKeyValue = createdApiKey?.token ?? existingKeyToken;
  const result = apiKeyValue
    ? (() => {
        const ctx: DataSourceBuildContext = {
          baseUrl: endpoint,
          apiKey: apiKeyValue,
          fieldValues,
        };
        return definition.build(ctx);
      })()
    : undefined;

  const handleCopy = async (filename: string, content: string) => {
    setCopyingFile(filename);
    try {
      const success = await copyToClipboard(content);
      if (!success) setError('Failed to copy to clipboard - please select and copy manually.');
    } finally {
      setTimeout(() => setCopyingFile(null), 300);
    }
  };

  const files = result?.files ?? (result ? [result] : []);

  return (
    <Modal
      title={
        <div className="flex items-center gap-2.5">
          <span className="flex h-9 w-9 shrink-0 items-center justify-center rounded-[10px] border border-gray-200 bg-gray-50 dark:border-gray-700 dark:bg-gray-900/40">
            <DataSourceIcon sourceId={definition.id} size={20} />
          </span>
          <span>{definition.name} config</span>
        </div>
      }
      open
      onCancel={onClose}
      footer={
        result
          ? [
              <Button key="close" onClick={onClose}>
                Close
              </Button>,
            ]
          : [
              <Button key="cancel" onClick={onClose}>
                Cancel
              </Button>,
              <Button key="generate" type="primary" loading={isGenerating} onClick={handleGenerate}>
                Generate config
              </Button>,
            ]
      }
      width={900}
      maskClosable={false}
    >
      {!result ? (
        <div className="space-y-4 py-2">
          <p className="text-sm text-gray-600 dark:text-gray-300">{definition.description}</p>
          {definition.suggestRealUsers && onOpenRealUsers && (
            <Alert
              type="info"
              showIcon
              message="Most sites want Real users instead"
              description="It takes one script tag, with no collector and no API key in the page, and shows page speed, errors and visits. Continue here only to send your own OpenTelemetry traces."
              action={
                <Button size="small" onClick={onOpenRealUsers}>
                  Open Real users
                </Button>
              }
            />
          )}
          <div>
            <label className="mb-1 block text-sm font-medium text-gray-700 dark:text-gray-200">
              API key
            </label>
            <Select
              className="w-full"
              allowClear
              showSearch
              optionFilterProp="label"
              placeholder="Create a new API key (default)"
              value={selectedKeyId}
              onChange={(value) => {
                setSelectedKeyId(value);
                setPastedToken('');
                setError(null);
              }}
              options={existingKeys.map((key) => ({
                value: key.id,
                label: `${key.name} (${key.tokenPrefix})`,
              }))}
            />
            <div className="mt-1 text-xs text-gray-500 dark:text-gray-400">
              Leave empty to create a new dedicated key, shown once. Or reuse an existing key to
              avoid creating one per config.
            </div>
          </div>

          {selectedKey ? (
            <div>
              <label className="mb-1 block text-sm font-medium text-gray-700 dark:text-gray-200">
                Value of &quot;{selectedKey.name}&quot;
              </label>
              <Input.Password
                value={pastedToken}
                onChange={(e) => setPastedToken(e.target.value)}
                placeholder={selectedKey.tokenPrefix}
                autoComplete="off"
              />
              <div className="mt-1 text-xs text-gray-500 dark:text-gray-400">
                Key values are stored hashed and can&apos;t be shown again, so paste the value you
                saved when creating it. It is checked against this key before use.
              </div>
            </div>
          ) : (
            <div>
              <label className="mb-1 block text-sm font-medium text-gray-700 dark:text-gray-200">
                New API key name
              </label>
              <Input value={keyName} onChange={(e) => setKeyName(e.target.value)} maxLength={100} />
            </div>
          )}

          {selectedKeyNeedsRelay && (
            <Alert
              type="info"
              showIcon
              message={`"Send via control plane" will be turned on for "${selectedKey?.name}", so the control plane's relay accepts it.`}
            />
          )}

          {relayAvailable && (
            <Checkbox checked={useRelay} onChange={(e) => setUseRelay(e.target.checked)}>
              <span className="text-sm font-medium text-gray-700 dark:text-gray-200">
                Send through the control plane
              </span>
              <div className="text-xs text-gray-500 dark:text-gray-400">
                For senders that can&apos;t reach this Site, such as developers&apos; machines or an
                AI provider&apos;s network. The control plane forwards the data to the Site.
              </div>
            </Checkbox>
          )}

          <div>
            <label className="mb-1 block text-sm font-medium text-gray-700 dark:text-gray-200">
              Obzly endpoint
            </label>
            <Input
              value={useRelay ? relayEndpoint() : baseUrl}
              disabled={useRelay}
              onChange={(e) => setBaseUrl(e.target.value)}
              placeholder={IS_CONTROL_PLANE ? 'https://your-site.example.com' : undefined}
            />
            <div className="mt-1 text-xs text-gray-500 dark:text-gray-400">
              {useRelay
                ? 'The control plane\'s relay for this Site. It only accepts API keys with "Send via control plane" turned on.'
                : IS_CONTROL_PLANE
                  ? "The Site's public URL, reachable from wherever this collector runs. Telemetry goes straight to the Site."
                  : "Must be reachable from wherever this collector runs - defaults to the URL you're using right now; change it if that source needs a different address."}
            </div>
          </div>

          {visibleFields.map((field) => (
            <div key={field.key}>
              {field.type !== 'checkbox' && (
                <label className="mb-1 block text-sm font-medium text-gray-700 dark:text-gray-200">
                  {field.label}
                </label>
              )}
              {field.type === 'checkbox' ? (
                <Checkbox
                  checked={fieldValues[field.key] === 'yes'}
                  onChange={(e) => updateField(field.key, e.target.checked ? 'yes' : 'no')}
                >
                  <span className="text-sm font-medium text-gray-700 dark:text-gray-200">
                    {field.label}
                  </span>
                </Checkbox>
              ) : field.options ? (
                <Select
                  className="w-full"
                  value={fieldValues[field.key]}
                  options={field.options}
                  onChange={(value: string) => updateField(field.key, value)}
                />
              ) : (
                <Input
                  value={fieldValues[field.key]}
                  placeholder={field.placeholder}
                  onChange={(e) => updateField(field.key, e.target.value)}
                />
              )}
              {field.helpText && (
                <div className="mt-1 text-xs text-gray-500 dark:text-gray-400">
                  {field.helpText}
                </div>
              )}
            </div>
          ))}

          {error && <Alert type="error" message={error} showIcon />}
        </div>
      ) : (
        <div className="space-y-3 py-2">
          <Alert
            type="warning"
            showIcon
            message={createdApiKey ? 'Save this now' : 'Contains an API key'}
            description={
              createdApiKey
                ? `The API key "${createdApiKey.name}" is embedded in this config and won't be shown again. If you lose it, delete this key in the API Keys page and generate a new config.`
                : `The existing API key "${selectedKey?.name}" is embedded in this config - treat the file as a secret.`
            }
          />
          {relayScopeAdded && (
            <Alert
              type="success"
              showIcon
              message={`"Send via control plane" is now on for "${selectedKey?.name}".`}
            />
          )}

          {files.map((file) => (
            <div key={file.filename} className="space-y-1">
              <div className="flex items-center justify-between">
                <code className="!font-mono text-sm font-medium text-gray-700 dark:text-gray-200">
                  {file.filename}
                </code>
                <Button
                  size="small"
                  icon={<CopyOutlined />}
                  loading={copyingFile === file.filename}
                  onClick={() => handleCopy(file.filename, file.content)}
                >
                  Copy
                </Button>
              </div>

              <div className="max-h-[40vh] overflow-auto rounded-xl border border-gray-200 dark:border-gray-700">
                <CodeHighlighter
                  language={file.language}
                  customStyle={{ margin: 0, fontSize: '12px' }}
                >
                  {file.content}
                </CodeHighlighter>
              </div>
            </div>
          ))}

          <div className="text-xs whitespace-pre-line text-gray-500 dark:text-gray-400">
            {result.instructions}
          </div>
        </div>
      )}
      {stepUpModal}
    </Modal>
  );
};
