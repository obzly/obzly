import {
  CheckCircleFilled,
  CopyOutlined,
  DeleteOutlined,
  EditOutlined,
  LoadingOutlined,
  PlusOutlined,
  WarningOutlined,
} from '@ant-design/icons';
import {
  App,
  Button,
  Checkbox,
  Input,
  Modal,
  Popconfirm,
  Spin,
  Switch,
  Table,
  Tag,
  Tooltip,
} from 'antd';
import type { ColumnsType } from 'antd/es/table';
import dayjs from 'dayjs';
import { useEffect, useState } from 'react';

import {
  type ApiKey,
  ApiKeyScope,
  type CreateApiKeyRequest,
  type UpdateApiKeyRequest,
  apiKeyApi,
} from '../../../entity/api-keys';
import { ApiKeyStatus } from '../../../entity/api-keys/model/ApiKeyStatus';
import type { ProjectResponse } from '../../../entity/projects';
import { projectApi } from '../../../entity/projects/api/projectApi';
import type { Project } from '../../../entity/projects/model/Project';
import { mfaApi } from '../../../entity/users';
import type { UserProfile } from '../../../entity/users';
import { ProjectRole } from '../../../entity/users/model/ProjectRole';
import { UserRole } from '../../../entity/users/model/UserRole';
import { copyToClipboard } from '../../../shared/lib';
import { MFAConfirmModal } from '../../../shared/ui/MFAConfirmModal';
import { isStepUpCancelled, useStepUp } from '../../../shared/ui/useStepUp';
import { Card } from '../../../shared/ui/v2';
import {
  OPTIONAL_SCOPES,
  SCOPE_HINTS,
  SCOPE_LABELS,
  SCOPE_USES,
  hasScope,
  orderedScopes,
  requestScopes,
  withScope,
} from '../lib/apiKeyScopes';
import { BANNER_WARN, ProjectPageShell } from './ProjectPageShell';

const INACTIVE_THRESHOLD_DAYS = 7;

const EMPTY_CREATE_FORM: { name: string; scopes: ApiKeyScope[] } = { name: '', scopes: [] };

interface Props {
  contentHeight: number;
  projectResponse: ProjectResponse;
  user: UserProfile;
  embedded?: boolean;
}

export function ProjectApiKeysComponent({ contentHeight, projectResponse, user, embedded }: Props) {
  const { message } = App.useApp();
  const { withStepUp, stepUpModal } = useStepUp();

  const [project, setProject] = useState<Project | undefined>(undefined);
  const [apiKeys, setApiKeys] = useState<ApiKey[]>([]);
  const [isLoadingProject, setIsLoadingProject] = useState(true);
  const [isLoadingApiKeys, setIsLoadingApiKeys] = useState(true);

  const [isCreateModalOpen, setIsCreateModalOpen] = useState(false);
  const [createForm, setCreateForm] = useState(EMPTY_CREATE_FORM);
  const [isCreating, setIsCreating] = useState(false);
  const [createNameError, setCreateNameError] = useState(false);

  const [editingKey, setEditingKey] = useState<{ id: string; name: string } | null>(null);
  const [editForm, setEditForm] = useState({ name: '' });
  const [isUpdating, setIsUpdating] = useState(false);
  const [editNameError, setEditNameError] = useState(false);

  const [processingKeys, setProcessingKeys] = useState<Set<string>>(new Set());
  const [deletingKeys, setDeletingKeys] = useState<Set<string>>(new Set());

  const [isTokenModalOpen, setIsTokenModalOpen] = useState(false);
  const [createdApiKey, setCreatedApiKey] = useState<ApiKey | null>(null);

  const [mfaEnabled, setMfaEnabled] = useState(false);
  const [pendingSingleDelete, setPendingSingleDelete] = useState<{
    id: string;
    name: string;
  } | null>(null);
  const [pendingBulkDelete, setPendingBulkDelete] = useState(false);

  const [selectedInactiveKeys, setSelectedInactiveKeys] = useState<string[]>([]);
  const [isBulkDeleting, setIsBulkDeleting] = useState(false);

  const canManageKeys =
    user.role === UserRole.ADMIN ||
    projectResponse.userRole === ProjectRole.OWNER ||
    projectResponse.userRole === ProjectRole.ADMIN;

  useEffect(() => {
    loadProjectSettings();
    loadApiKeys();
  }, [projectResponse.id]);

  useEffect(() => {
    mfaApi
      .getStatus()
      .then((status) => setMfaEnabled(status.enabled))
      .catch(() => {
        // Best-effort - if this fails, delete actions just fall back to the
        // plain confirmation dialog instead of the MFA step-up prompt.
      });
  }, []);

  const loadProjectSettings = async () => {
    setIsLoadingProject(true);
    try {
      const projectData = await projectApi.getProject(projectResponse.id);
      setProject(projectData);
    } catch (error: unknown) {
      const errorMessage =
        error instanceof Error ? error.message : 'Failed to load project settings';
      message.error(errorMessage);
    } finally {
      setIsLoadingProject(false);
    }
  };

  const loadApiKeys = async () => {
    setIsLoadingApiKeys(true);
    try {
      const response = await apiKeyApi.getApiKeys(projectResponse.id);
      setApiKeys(response.apiKeys);
    } catch (error: unknown) {
      const errorMessage = error instanceof Error ? error.message : 'Failed to load API keys';
      message.error(errorMessage);
    } finally {
      setIsLoadingApiKeys(false);
    }
  };

  const handleCreateApiKey = async () => {
    if (!createForm.name.trim()) {
      setCreateNameError(true);
      message.error('API key name is required');
      return;
    }
    setCreateNameError(false);
    setIsCreating(true);

    try {
      const request: CreateApiKeyRequest = {
        name: createForm.name.trim(),
        scopes: requestScopes(createForm.scopes),
      };
      const newApiKey = await withStepUp(
        {
          title: 'Confirm new API key',
          action: `creating the API key "${request.name}"`,
          confirmText: 'Create API key',
        },
        (mfaCode) => apiKeyApi.createApiKey(projectResponse.id, { ...request, mfaCode }),
      );

      setCreateForm(EMPTY_CREATE_FORM);
      setIsCreateModalOpen(false);

      // Show the token in a modal since it's only shown once
      if (newApiKey.token) {
        setCreatedApiKey(newApiKey);
        setTimeout(() => {
          setIsTokenModalOpen(true);
        }, 100); // Small delay to ensure create modal is fully closed
      } else {
        Modal.error({
          title: 'API Key Creation Issue',
          content: 'The API key was created but no token was returned. Please contact support.',
        });
      }

      setApiKeys((prev) => [newApiKey, ...prev]);
    } catch (error: unknown) {
      if (isStepUpCancelled(error)) return;
      const errorMessage = error instanceof Error ? error.message : 'Failed to create API key';
      message.error(errorMessage);
    } finally {
      setIsCreating(false);
    }
  };

  const handleUpdateApiKey = async () => {
    if (!editingKey || !editForm.name.trim()) {
      setEditNameError(true);
      message.error('API key name is required');
      return;
    }
    setEditNameError(false);
    setIsUpdating(true);

    try {
      const request: UpdateApiKeyRequest = { name: editForm.name.trim() };
      await apiKeyApi.updateApiKey(projectResponse.id, editingKey.id, request);

      setApiKeys((prev) =>
        prev.map((key) =>
          key.id === editingKey.id ? { ...key, name: editForm.name.trim() } : key,
        ),
      );

      setEditingKey(null);
      setEditForm({ name: '' });
      message.success('API key updated successfully');
    } catch (error: unknown) {
      const errorMessage = error instanceof Error ? error.message : 'Failed to update API key';
      message.error(errorMessage);
    } finally {
      setIsUpdating(false);
    }
  };

  const handleToggleStatus = async (apiKeyId: string, currentStatus: ApiKeyStatus) => {
    const newStatus =
      currentStatus === ApiKeyStatus.ACTIVE ? ApiKeyStatus.DISABLED : ApiKeyStatus.ACTIVE;

    setApiKeys((prev) =>
      prev.map((key) => (key.id === apiKeyId ? { ...key, status: newStatus } : key)),
    );
    setProcessingKeys((prev) => new Set(prev).add(apiKeyId));

    try {
      const request: UpdateApiKeyRequest = { status: newStatus };
      const verb = newStatus === ApiKeyStatus.ACTIVE ? 'enabling' : 'disabling';
      await withStepUp({ title: 'Confirm key change', action: `${verb} the API key` }, (mfaCode) =>
        apiKeyApi.updateApiKey(projectResponse.id, apiKeyId, { ...request, mfaCode }),
      );

      const statusText = newStatus === ApiKeyStatus.ACTIVE ? 'enabled' : 'disabled';
      message.success(`API key ${statusText} successfully`);
    } catch (error: unknown) {
      if (!isStepUpCancelled(error)) {
        const errorMessage =
          error instanceof Error ? error.message : 'Failed to update API key status';
        message.error(errorMessage);
      }

      const revertStatus =
        newStatus === ApiKeyStatus.ACTIVE ? ApiKeyStatus.DISABLED : ApiKeyStatus.ACTIVE;
      setApiKeys((prev) =>
        prev.map((key) => (key.id === apiKeyId ? { ...key, status: revertStatus } : key)),
      );
    } finally {
      setProcessingKeys((prev) => {
        const newSet = new Set(prev);
        newSet.delete(apiKeyId);
        return newSet;
      });
    }
  };

  const handleToggleScope = async (apiKey: ApiKey, scope: ApiKeyScope, on: boolean) => {
    const previousScopes = apiKey.scopes;
    const nextScopes = withScope(previousScopes, scope, on);
    setApiKeys((prev) =>
      prev.map((key) => (key.id === apiKey.id ? { ...key, scopes: nextScopes } : key)),
    );
    setProcessingKeys((prev) => new Set(prev).add(apiKey.id));

    try {
      await withStepUp(
        {
          title: 'Confirm key change',
          action: `${on ? 'adding' : 'removing'} the ${SCOPE_LABELS[scope]} scope on "${apiKey.name}"`,
        },
        (mfaCode) =>
          apiKeyApi.updateApiKey(projectResponse.id, apiKey.id, {
            scopes: requestScopes(nextScopes),
            mfaCode,
          }),
      );
      message.success(
        `${SCOPE_LABELS[scope]} scope ${on ? 'added to' : 'removed from'} "${apiKey.name}"`,
      );
    } catch (error: unknown) {
      if (!isStepUpCancelled(error)) {
        message.error(error instanceof Error ? error.message : 'Failed to change the key scopes');
      }
      setApiKeys((prev) =>
        prev.map((key) => (key.id === apiKey.id ? { ...key, scopes: previousScopes } : key)),
      );
    } finally {
      setProcessingKeys((prev) => {
        const newSet = new Set(prev);
        newSet.delete(apiKey.id);
        return newSet;
      });
    }
  };

  // Throws so callers choose: a message (plain confirm) or an inline error in
  // MFAConfirmModal, which stays open.
  const performDeleteApiKey = async (apiKeyId: string, apiKeyName: string, mfaCode?: string) => {
    setDeletingKeys((prev) => new Set(prev).add(apiKeyId));

    try {
      await apiKeyApi.deleteApiKey(projectResponse.id, apiKeyId, mfaCode ? { mfaCode } : undefined);
      setApiKeys((prev) => prev.filter((key) => key.id !== apiKeyId));
      setSelectedInactiveKeys((prev) => prev.filter((id) => id !== apiKeyId));
      message.success(`API key "${apiKeyName}" deleted successfully`);
    } finally {
      setDeletingKeys((prev) => {
        const newSet = new Set(prev);
        newSet.delete(apiKeyId);
        return newSet;
      });
    }
  };

  const handleDeleteApiKeyNoMfa = async (apiKeyId: string, apiKeyName: string) => {
    try {
      await performDeleteApiKey(apiKeyId, apiKeyName);
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to delete API key');
    }
  };

  const requestDeleteApiKey = (apiKeyId: string, apiKeyName: string) => {
    if (mfaEnabled) {
      setPendingSingleDelete({ id: apiKeyId, name: apiKeyName });
    } else {
      void handleDeleteApiKeyNoMfa(apiKeyId, apiKeyName);
    }
  };

  const performBulkDelete = async (mfaCode?: string) => {
    setIsBulkDeleting(true);

    try {
      const response = await apiKeyApi.bulkDeleteApiKeys(projectResponse.id, {
        apiKeyIds: selectedInactiveKeys,
        mfaCode,
      });
      setApiKeys((prev) => prev.filter((key) => !selectedInactiveKeys.includes(key.id)));
      message.success(
        `${response.deletedCount} inactive API key${response.deletedCount !== 1 ? 's' : ''} deleted successfully`,
      );
      setSelectedInactiveKeys([]);
    } finally {
      setIsBulkDeleting(false);
    }
  };

  const handleBulkDeleteNoMfa = async () => {
    try {
      await performBulkDelete();
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to delete API keys');
    }
  };

  const requestBulkDelete = () => {
    if (selectedInactiveKeys.length === 0) return;
    if (mfaEnabled) {
      setPendingBulkDelete(true);
    } else {
      void handleBulkDeleteNoMfa();
    }
  };

  const startEditing = (apiKey: ApiKey) => {
    setEditingKey({ id: apiKey.id, name: apiKey.name });
    setEditForm({ name: apiKey.name });
    setEditNameError(false);
  };

  const cancelEditing = () => {
    setEditingKey(null);
    setEditForm({ name: '' });
    setEditNameError(false);
  };

  const columns: ColumnsType<ApiKey> = [
    {
      title: 'Name',
      dataIndex: 'name',
      key: 'name',
      width: 300,
      render: (name: string, record: ApiKey) => {
        if (editingKey && editingKey.id === record.id) {
          return (
            <div className="flex flex-wrap items-center gap-1.5">
              <div>
                <Input
                  value={editForm.name}
                  onChange={(e) => {
                    setEditNameError(false);
                    setEditForm({ name: e.target.value });
                  }}
                  onPressEnter={handleUpdateApiKey}
                  status={editNameError ? 'error' : undefined}
                  placeholder="Enter API key name"
                  maxLength={100}
                  size="small"
                  style={{ width: 200 }}
                />
              </div>

              <Button
                type="primary"
                size="small"
                onClick={handleUpdateApiKey}
                loading={isUpdating}
                disabled={isUpdating}
                className="border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700"
              >
                Save
              </Button>

              <Button size="small" onClick={cancelEditing} disabled={isUpdating}>
                Cancel
              </Button>
            </div>
          );
        }
        return <span className="font-medium">{name}</span>;
      },
    },
    {
      title: 'Token prefix',
      dataIndex: 'tokenPrefix',
      key: 'tokenPrefix',
      width: 150,
      render: (tokenPrefix: string) => (
        <code className="rounded-md bg-gray-100 px-2 py-0.5 !font-mono text-xs text-gray-700 dark:bg-gray-700 dark:text-gray-200">
          {tokenPrefix}...
        </code>
      ),
    },
    {
      title: 'Scopes',
      key: 'scopes',
      width: 260,
      render: (_, record: ApiKey) => (
        <div className="flex flex-wrap items-center gap-1.5">
          {orderedScopes(record.scopes)
            .filter((scope) => scope === ApiKeyScope.INGEST || !canManageKeys)
            .map((scope) => (
              <Tooltip key={scope} title={SCOPE_HINTS[scope]}>
                <Tag className="m-0">{SCOPE_LABELS[scope]}</Tag>
              </Tooltip>
            ))}
          {canManageKeys &&
            OPTIONAL_SCOPES.map((scope) => (
              <Tooltip key={scope} title={SCOPE_HINTS[scope]}>
                <Checkbox
                  aria-label={`${record.name} ${SCOPE_LABELS[scope]} scope`}
                  checked={hasScope(record, scope)}
                  disabled={processingKeys.has(record.id)}
                  onChange={(e) => handleToggleScope(record, scope, e.target.checked)}
                >
                  <span className="text-xs text-gray-600 dark:text-gray-300">
                    {SCOPE_LABELS[scope]}
                  </span>
                </Checkbox>
              </Tooltip>
            ))}
        </div>
      ),
    },
    {
      title: 'Status',
      dataIndex: 'status',
      key: 'status',
      width: 120,
      render: (status: ApiKeyStatus, record: ApiKey) => (
        <div className="flex items-center space-x-2">
          {canManageKeys && (
            <Switch
              aria-label={`${record.name} active`}
              checked={status === ApiKeyStatus.ACTIVE}
              onChange={() => handleToggleStatus(record.id, status)}
              loading={processingKeys.has(record.id)}
              disabled={processingKeys.has(record.id)}
              size="small"
            />
          )}
        </div>
      ),
    },
    {
      title: 'Last used',
      dataIndex: 'lastUsedAt',
      key: 'lastUsedAt',
      width: 200,
      render: (lastUsedAt: Date | null) => {
        if (!lastUsedAt) {
          return <span className="text-sm text-gray-400 italic dark:text-gray-400">Never</span>;
        }
        const date = dayjs(lastUsedAt);
        return (
          <div className="text-sm text-gray-600 dark:text-gray-300">
            <div>{date.format('MMM D, YYYY')}</div>
            <div className="text-xs text-gray-400 dark:text-gray-400">
              {date.format('HH:mm')} ({date.fromNow()})
            </div>
          </div>
        );
      },
    },
    {
      title: 'Created',
      dataIndex: 'createdAt',
      key: 'createdAt',
      width: 200,
      render: (createdAt: Date) => {
        const date = dayjs(createdAt);
        return (
          <div className="text-sm text-gray-600 dark:text-gray-300">
            <div>{date.format('MMM D, YYYY')}</div>
            <div className="text-xs text-gray-400 dark:text-gray-400">
              {date.format('HH:mm')} ({date.fromNow()})
            </div>
          </div>
        );
      },
    },
    {
      title: 'Actions',
      key: 'actions',
      width: 120,
      render: (_, record: ApiKey) => {
        if (!canManageKeys) return null;

        const deleteButton = (
          <Button
            type="text"
            size="small"
            aria-label="Delete API key"
            icon={<DeleteOutlined />}
            danger
            loading={deletingKeys.has(record.id)}
            disabled={deletingKeys.has(record.id) || processingKeys.has(record.id)}
            onClick={mfaEnabled ? () => requestDeleteApiKey(record.id, record.name) : undefined}
          />
        );

        return (
          <div className="flex items-center space-x-2">
            <Tooltip title="Edit name">
              <Button
                type="text"
                size="small"
                aria-label="Edit name"
                icon={<EditOutlined />}
                onClick={() => startEditing(record)}
                disabled={!!editingKey || processingKeys.has(record.id)}
              />
            </Tooltip>

            <Tooltip title="Delete API key">
              {mfaEnabled ? (
                deleteButton
              ) : (
                <Popconfirm
                  title="Delete API key"
                  description={`Are you sure you want to delete "${record.name}"? This action cannot be undone.`}
                  onConfirm={() => handleDeleteApiKeyNoMfa(record.id, record.name)}
                  okText="Delete"
                  cancelText="Cancel"
                  okButtonProps={{ danger: true }}
                >
                  {deleteButton}
                </Popconfirm>
              )}
            </Tooltip>
          </div>
        );
      },
    },
  ];

  const isInactiveKey = (key: ApiKey) => {
    const lastActivity = key.lastUsedAt ?? key.createdAt;
    return dayjs(lastActivity).isBefore(dayjs().subtract(INACTIVE_THRESHOLD_DAYS, 'day'));
  };

  const inactiveApiKeys = apiKeys.filter(isInactiveKey);

  const inactiveColumns: ColumnsType<ApiKey> = [
    {
      title: 'Name',
      dataIndex: 'name',
      key: 'name',
      width: 300,
      render: (name: string) => <span className="font-medium">{name}</span>,
    },
    {
      title: 'Token prefix',
      dataIndex: 'tokenPrefix',
      key: 'tokenPrefix',
      width: 150,
      render: (tokenPrefix: string) => (
        <code className="rounded-md bg-gray-100 px-2 py-0.5 !font-mono text-xs text-gray-700 dark:bg-gray-700 dark:text-gray-200">
          {tokenPrefix}...
        </code>
      ),
    },
    {
      title: 'Last used',
      dataIndex: 'lastUsedAt',
      key: 'lastUsedAt',
      width: 200,
      render: (lastUsedAt: Date | null) =>
        lastUsedAt ? (
          <span className="text-sm text-gray-600 dark:text-gray-300">
            {dayjs(lastUsedAt).fromNow()}
          </span>
        ) : (
          <span className="text-sm text-gray-400 italic dark:text-gray-400">Never</span>
        ),
    },
    {
      title: 'Created',
      dataIndex: 'createdAt',
      key: 'createdAt',
      width: 150,
      render: (createdAt: Date) => (
        <span className="text-sm text-gray-600 dark:text-gray-300">
          {dayjs(createdAt).format('MMM D, YYYY')}
        </span>
      ),
    },
  ];

  const isLoading = isLoadingProject || isLoadingApiKeys;

  return (
    <ProjectPageShell
      embedded={embedded}
      contentHeight={contentHeight}
      title="Settings"
      subtitle={projectResponse.name}
    >
      {!canManageKeys && (
        <div className={BANNER_WARN}>
          You don&apos;t have permission to manage API keys. Only project owners, project admins,
          and system administrators can create, edit, or delete API keys.
        </div>
      )}

      {project && !project.isApiKeyRequired && (
        <div className={`flex items-start gap-2 ${BANNER_WARN}`}>
          <WarningOutlined className="mt-0.5" />
          <div>
            <div className="font-semibold">API key validation disabled</div>
            <div className="mt-0.5 text-gray-600 dark:text-gray-300">
              API key validation is currently disabled in project settings. API keys created here
              won&apos;t be enforced for log ingestion.{' '}
              <span className="font-medium">
                Enable &quot;Require API key&quot; in Settings to enforce API key validation.
              </span>
            </div>
          </div>
        </div>
      )}

      <Card
        title="API keys"
        subtitle={
          isLoading
            ? undefined
            : apiKeys.length === 0
              ? 'No API keys found'
              : `${apiKeys.length} API key${apiKeys.length !== 1 ? 's' : ''}`
        }
        extra={
          canManageKeys && (
            <Button
              type="primary"
              icon={<PlusOutlined />}
              onClick={() => setIsCreateModalOpen(true)}
              disabled={isLoading}
            >
              Create API key
            </Button>
          )
        }
      >
        {isLoading ? (
          <div className="flex h-64 items-center justify-center">
            <Spin indicator={<LoadingOutlined spin />} size="large" />
          </div>
        ) : (
          <Table
            columns={columns}
            dataSource={apiKeys}
            pagination={false}
            rowKey="id"
            size="small"
            scroll={{ x: 1020 }}
            locale={{
              emptyText: (
                <div className="py-8 text-center text-gray-500 dark:text-gray-300">
                  <div className="mb-2">No API keys created yet</div>
                  {canManageKeys && (
                    <div className="text-sm">Click &quot;Create API key&quot; to get started</div>
                  )}
                </div>
              ),
            }}
          />
        )}
      </Card>

      {!isLoading && canManageKeys && inactiveApiKeys.length > 0 && (
        <Card
          title="Inactive API keys"
          subtitle={`Not used in the last ${INACTIVE_THRESHOLD_DAYS} days (${inactiveApiKeys.length})`}
          extra={
            mfaEnabled ? (
              <Button
                danger
                icon={<DeleteOutlined />}
                disabled={selectedInactiveKeys.length === 0}
                loading={isBulkDeleting}
                onClick={requestBulkDelete}
              >
                Delete selected ({selectedInactiveKeys.length})
              </Button>
            ) : (
              <Popconfirm
                title="Delete selected API keys"
                description={`Delete ${selectedInactiveKeys.length} inactive API key(s)? This action cannot be undone.`}
                onConfirm={handleBulkDeleteNoMfa}
                okText="Delete"
                cancelText="Cancel"
                okButtonProps={{ danger: true }}
                disabled={selectedInactiveKeys.length === 0}
              >
                <Button
                  danger
                  icon={<DeleteOutlined />}
                  disabled={selectedInactiveKeys.length === 0}
                  loading={isBulkDeleting}
                >
                  Delete selected ({selectedInactiveKeys.length})
                </Button>
              </Popconfirm>
            )
          }
        >
          <Table
            columns={inactiveColumns}
            dataSource={inactiveApiKeys}
            pagination={false}
            rowKey="id"
            size="small"
            scroll={{ x: 640 }}
            rowSelection={{
              selectedRowKeys: selectedInactiveKeys,
              onChange: (keys) => setSelectedInactiveKeys(keys as string[]),
            }}
          />
        </Card>
      )}

      <Modal
        title="Create new API key"
        open={isCreateModalOpen}
        onOk={handleCreateApiKey}
        onCancel={() => {
          setIsCreateModalOpen(false);
          setCreateForm(EMPTY_CREATE_FORM);
          setCreateNameError(false);
        }}
        confirmLoading={isCreating}
        okText="Create API key"
        cancelText="Cancel"
        okButtonProps={{
          className: 'border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700',
        }}
      >
        <div className="py-4">
          <div className="mb-4">
            <div className="mb-2 font-medium text-gray-900 dark:text-gray-100">API key name</div>
            <Input
              value={createForm.name}
              onChange={(e) => {
                setCreateNameError(false);
                setCreateForm({ ...createForm, name: e.target.value });
              }}
              placeholder="Enter a descriptive name for this API key"
              maxLength={100}
              status={createNameError ? 'error' : undefined}
            />
            <div className="mt-1 text-xs text-gray-500 dark:text-gray-300">
              Choose a name that helps you identify this key&apos;s purpose (e.g.,
              &quot;Production&quot;, &quot;Cloud probe&quot;)
            </div>
          </div>

          <div>
            <div className="mb-2 font-medium text-gray-900 dark:text-gray-100">Scopes</div>
            <div className="text-sm text-gray-600 dark:text-gray-300">
              <Tag className="m-0">{SCOPE_LABELS[ApiKeyScope.INGEST]}</Tag>{' '}
              {SCOPE_HINTS[ApiKeyScope.INGEST]}
            </div>
            {OPTIONAL_SCOPES.map((scope) => (
              <div key={scope} className="mt-2">
                <Checkbox
                  checked={createForm.scopes.includes(scope)}
                  onChange={(e) =>
                    setCreateForm({
                      ...createForm,
                      scopes: withScope(createForm.scopes, scope, e.target.checked),
                    })
                  }
                >
                  {SCOPE_LABELS[scope]} ({SCOPE_USES[scope]})
                </Checkbox>
                <div className="mt-1 text-xs text-gray-500 dark:text-gray-300">
                  {SCOPE_HINTS[scope]}
                </div>
              </div>
            ))}
            <div className="mt-2 text-xs text-gray-500 dark:text-gray-300">
              Collectors and SDKs need neither.
            </div>
          </div>
        </div>
      </Modal>

      <Modal
        title={
          <div className="flex items-center gap-2">
            <CheckCircleFilled className="!text-[var(--v2-accent)]" />
            API key created successfully
          </div>
        }
        open={isTokenModalOpen}
        onCancel={() => {
          setIsTokenModalOpen(false);
          setCreatedApiKey(null);
        }}
        footer={[
          <Button
            key="close"
            type="primary"
            onClick={() => {
              setIsTokenModalOpen(false);
              setCreatedApiKey(null);
            }}
            className="border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700"
          >
            I have saved the token
          </Button>,
        ]}
        width={700}
        centered
        maskClosable={false}
        closable={false}
      >
        {createdApiKey && (
          <div className="mt-6">
            <div className="mb-4">
              <div className="mb-2 font-medium text-gray-900 dark:text-gray-100">API key name:</div>
              <div className="text-gray-700 dark:text-gray-200">{createdApiKey.name}</div>
            </div>

            <div className="mb-4">
              <div className="mb-2 font-medium text-gray-900 dark:text-gray-100">Scopes:</div>
              <div className="text-gray-700 dark:text-gray-200">
                {orderedScopes(createdApiKey.scopes)
                  .map((scope) => SCOPE_LABELS[scope])
                  .join(', ')}
              </div>
            </div>

            <div className="mb-4">
              <div className="mb-2 font-medium text-gray-900 dark:text-gray-100">
                Full API token:
              </div>
              <div className="border-accent-500/30 rounded-xl border bg-[var(--v2-ok-soft)] p-4">
                <div className="flex items-center justify-between gap-3">
                  <code className="!font-mono text-sm break-all text-[var(--v2-accent)] select-all">
                    {createdApiKey.token}
                  </code>
                  <Button
                    type="primary"
                    icon={<CopyOutlined />}
                    onClick={async () => {
                      if (createdApiKey.token) {
                        const success = await copyToClipboard(createdApiKey.token);
                        if (success) {
                          message.success('API token copied to clipboard!');
                        } else {
                          message.error(
                            'Failed to copy token to clipboard. Please select and copy the token manually.',
                          );
                        }
                      }
                    }}
                    className="shrink-0"
                  >
                    Copy token
                  </Button>
                </div>
              </div>
            </div>
          </div>
        )}
      </Modal>

      {pendingSingleDelete && (
        <MFAConfirmModal
          open
          title="Confirm deletion"
          description={`Enter your current 6-digit authenticator code to confirm deleting "${pendingSingleDelete.name}".`}
          confirmText="Delete API key"
          onCancel={() => setPendingSingleDelete(null)}
          onConfirm={async (code) => {
            await performDeleteApiKey(pendingSingleDelete.id, pendingSingleDelete.name, code);
            setPendingSingleDelete(null);
          }}
        />
      )}

      {stepUpModal}

      {pendingBulkDelete && (
        <MFAConfirmModal
          open
          title="Confirm deletion"
          description={`Enter your current 6-digit authenticator code to confirm deleting ${selectedInactiveKeys.length} inactive API key(s).`}
          confirmText="Delete API keys"
          onCancel={() => setPendingBulkDelete(false)}
          onConfirm={async (code) => {
            await performBulkDelete(code);
            setPendingBulkDelete(false);
          }}
        />
      )}
    </ProjectPageShell>
  );
}
