import { LoadingOutlined } from '@ant-design/icons';
import {
  Alert,
  App,
  Button,
  Checkbox,
  Input,
  Modal,
  Popconfirm,
  Select,
  Spin,
  Table,
  Tag,
  Typography,
} from 'antd';
import { type JSX, useEffect, useState } from 'react';

import { IS_CONTROL_PLANE, getApplicationServer } from '../../../constants';
import {
  type AccessToken,
  MCP_WRITE_SCOPE,
  type OAuthConnectedApp,
  TOOLSET_ALL,
  TOOLSET_WRITE,
  type TokenActivity,
  type TokenCall,
  type TokenScope,
  type ToolsetInfo,
  accessTokenApi,
  mfaApi,
  oauthApi,
} from '../../../entity/users';
import { StringUtils } from '../../../shared/lib';
import { defaultTokenScope, projectSummary, siteSummary, toolsetSummary } from '../lib/tokenScope';
import { useTokenScopeOptions } from '../lib/useTokenScopeOptions';
import { TokenScopeFields } from './TokenScopeFields';

const EXPIRY_OPTIONS = [
  { value: 30, label: '30 days' },
  { value: 90, label: '90 days' },
  { value: 365, label: '1 year' },
];

const formatDate = (value?: string | null): string =>
  value ? new Date(value).toLocaleDateString() : 'Never';

const formatTime = (value?: string | null): string =>
  value ? new Date(value).toLocaleString() : '';

const OUTCOME_COLOR: Record<TokenCall['outcome'], string> = {
  ok: 'green',
  failed: 'red',
  refused: 'orange',
};

const activityLabel = (activity?: TokenActivity | null): string => {
  if (!activity || activity.calls === 0) return 'No calls';
  const failed = activity.failed > 0 ? `, ${activity.failed} failed or refused` : '';
  return `${activity.calls.toLocaleString()} calls${failed}`;
};

// Write turned off on the server: tokens that hold the scope are served read-only.
const accessLabel = (writeAvailable: boolean, scopes?: string[]): string =>
  writeAvailable && scopes?.includes(MCP_WRITE_SCOPE) ? 'Read & write' : 'Read-only';

const mcpUrl = (): string => `${getApplicationServer()}/mcp`;

const claudeCodeCommand = (token: string): string =>
  `claude mcp add --transport http obzly ${mcpUrl()} --header "Authorization: Bearer ${token}"`;

const jsonConfig = (token: string): string =>
  JSON.stringify(
    { mcpServers: { obzly: { url: mcpUrl(), headers: { Authorization: `Bearer ${token}` } } } },
    null,
    2,
  );

/** Personal access tokens for AI assistants (the MCP endpoint), plus setup snippets. */
export const AccessTokensComponent = (): JSX.Element => {
  const { message } = App.useApp();

  const [tokens, setTokens] = useState<AccessToken[]>([]);
  const [isLoading, setLoading] = useState(true);
  const [mfaEnabled, setMfaEnabled] = useState(false);
  const [isCreateOpen, setCreateOpen] = useState(false);
  const [name, setName] = useState('');
  const [expiresInDays, setExpiresInDays] = useState(90);
  const [mfaCode, setMfaCode] = useState('');
  const [allowWrite, setAllowWrite] = useState(false);
  const [writeAvailable, setWriteAvailable] = useState(false);
  const [isCreating, setCreating] = useState(false);
  const [createError, setCreateError] = useState('');
  const [createdToken, setCreatedToken] = useState<string | null>(null);
  const [apps, setApps] = useState<OAuthConnectedApp[]>([]);
  const [toolsets, setToolsets] = useState<ToolsetInfo[]>([]);
  const [activityDays, setActivityDays] = useState(30);
  const [scope, setScope] = useState<TokenScope>(defaultTokenScope());
  const [editing, setEditing] = useState<AccessToken | null>(null);
  const [editScope, setEditScope] = useState<TokenScope>(defaultTokenScope());
  const [editMfaCode, setEditMfaCode] = useState('');
  const [isSaving, setSaving] = useState(false);
  const [editError, setEditError] = useState('');
  const [activityOf, setActivityOf] = useState<{ id: string; name: string } | null>(null);
  const [calls, setCalls] = useState<TokenCall[]>([]);
  const [isActivityLoading, setActivityLoading] = useState(false);
  // Site and project names are only fetched when a dialog or a limited token needs them.
  const needsScopeOptions =
    isCreateOpen ||
    editing !== null ||
    activityOf !== null ||
    [...tokens, ...apps].some(
      (item) => (item.scope?.projects.length ?? 0) > 0 || (item.scope?.sites.length ?? 0) > 0,
    );
  const scopeOptions = useTokenScopeOptions(needsScopeOptions);

  const loadTokens = async () => {
    try {
      const response = await accessTokenApi.list();
      setTokens(response.accessTokens);
      setWriteAvailable(response.writeAvailable);
      setToolsets(response.toolsets);
      setActivityDays(response.activityDays);
    } catch (e) {
      message.error(StringUtils.capitalizeFirstLetter((e as Error).message));
    } finally {
      setLoading(false);
    }
  };

  const loadApps = async () => {
    try {
      setApps(await oauthApi.listConnectedApps());
    } catch {
      setApps([]);
    }
  };

  const revokeApp = async (app: OAuthConnectedApp) => {
    try {
      await oauthApi.revokeConnectedApp(app.id);
      message.success(`Disconnected ${app.clientName}`);
      await loadApps();
    } catch (e) {
      message.error(StringUtils.capitalizeFirstLetter((e as Error).message));
    }
  };

  const openCreate = () => {
    setName('');
    setExpiresInDays(90);
    setMfaCode('');
    setAllowWrite(false);
    setScope(defaultTokenScope());
    setCreateError('');
    setCreateOpen(true);
  };

  const openEdit = (token: AccessToken) => {
    const canWrite = token.scopes.includes(MCP_WRITE_SCOPE);
    // A token from before toolsets has every one: show them all ticked.
    const toolsetNames = token.scope.toolsets.includes(TOOLSET_ALL)
      ? toolsets.map((toolset) => toolset.name).filter((name) => canWrite || name !== TOOLSET_WRITE)
      : token.scope.toolsets;
    setEditScope({ ...token.scope, toolsets: toolsetNames });
    setEditMfaCode('');
    setEditError('');
    setEditing(token);
  };

  const saveEdit = async () => {
    if (!editing) return;
    if (mfaEnabled && editMfaCode.length !== 6) {
      setEditError('Enter the 6-digit code from your authenticator app');
      return;
    }
    setSaving(true);
    setEditError('');
    try {
      await accessTokenApi.update(editing.id, editScope, editMfaCode);
      message.success(`Updated "${editing.name}"`);
      setEditing(null);
      await loadTokens();
    } catch (e) {
      setEditError(StringUtils.capitalizeFirstLetter((e as Error).message));
    } finally {
      setSaving(false);
    }
  };

  const openActivity = async (id: string, name: string) => {
    setActivityOf({ id, name });
    setCalls([]);
    setActivityLoading(true);
    try {
      setCalls(await accessTokenApi.activity(id));
    } catch (e) {
      message.error(StringUtils.capitalizeFirstLetter((e as Error).message));
    } finally {
      setActivityLoading(false);
    }
  };

  const scopeCell = (tokenScope?: TokenScope) => {
    if (!tokenScope) return 'All tools';
    return (
      <div className="flex flex-col text-xs text-gray-600 dark:text-gray-300">
        <span>{toolsetSummary(tokenScope, toolsets)}</span>
        {IS_CONTROL_PLANE && <span>{siteSummary(tokenScope, scopeOptions.sites)}</span>}
        <span>{projectSummary(tokenScope, scopeOptions.projects)}</span>
      </div>
    );
  };

  const activityCell = (id: string, name: string, activity?: TokenActivity | null) => (
    <div className="flex flex-col items-start text-xs text-gray-600 dark:text-gray-300">
      <span>{activityLabel(activity)}</span>
      {activity?.lastCallAt && <span>Last {formatTime(activity.lastCallAt)}</span>}
      <Button
        type="link"
        size="small"
        className="!h-auto !p-0 !text-xs"
        onClick={() => openActivity(id, name)}
      >
        Recent calls
      </Button>
    </div>
  );

  const create = async () => {
    if (!name.trim()) {
      setCreateError('Give the token a name, e.g. "Claude Code on my laptop"');
      return;
    }
    if (mfaEnabled && mfaCode.length !== 6) {
      setCreateError('Enter the 6-digit code from your authenticator app');
      return;
    }

    setCreating(true);
    setCreateError('');
    try {
      const response = await accessTokenApi.create(
        name.trim(),
        expiresInDays,
        mfaCode,
        allowWrite,
        scope,
      );
      setCreateOpen(false);
      setCreatedToken(response.token);
      await loadTokens();
    } catch (e) {
      setCreateError(StringUtils.capitalizeFirstLetter((e as Error).message));
    } finally {
      setCreating(false);
    }
  };

  const revoke = async (token: AccessToken) => {
    try {
      await accessTokenApi.revoke(token.id);
      message.success(`Revoked "${token.name}"`);
      await loadTokens();
    } catch (e) {
      message.error(StringUtils.capitalizeFirstLetter((e as Error).message));
    }
  };

  useEffect(() => {
    loadTokens();
    loadApps();
    mfaApi
      .getStatus()
      .then((status) => setMfaEnabled(status.enabled))
      .catch(() => setMfaEnabled(false));
  }, []);

  return (
    <div className="flex max-w-4xl flex-col gap-4">
      <div className="text-sm text-gray-500 dark:text-gray-400">
        Let AI assistants such as Claude Code or Cursor query your logs, traces and metrics through
        MCP. A token has read-only access to what your account can see, limited to the sites,
        projects and tools you choose, unless you also allow changes when you create it, and works
        on <code>{mcpUrl()}</code>. Every call it makes is recorded: see each token&apos;s recent
        calls below. It also reads this server&apos;s Prometheus- and Jaeger-compatible query APIs,
        for example from a Grafana datasource (send it as <code>Authorization: Bearer</code>). On a
        Site behind a control plane, use a project API key with the &quot;Read metrics and
        traces&quot; scope instead.
      </div>

      <div className="rounded-xl bg-gray-50 px-3.5 py-3 text-[13.5px] text-gray-600 dark:bg-gray-900/40 dark:text-gray-300">
        <b className="font-semibold text-gray-900 dark:text-gray-50">
          claude.ai and Claude Desktop:
        </b>{' '}
        add a custom connector with the URL{' '}
        <Typography.Text code copyable>
          {mcpUrl()}
        </Typography.Text>{' '}
        and sign in when asked.{' '}
        <b className="font-semibold text-gray-900 dark:text-gray-50">
          Claude Code, Cursor and other tools:
        </b>{' '}
        create a token below.
      </div>

      {apps.length > 0 && (
        <div className="flex flex-col gap-2 border-t border-gray-200 pt-3 dark:border-gray-700">
          <div className="text-sm font-semibold text-gray-900 dark:text-gray-50">
            Connected apps
          </div>
          <Table<OAuthConnectedApp>
            size="small"
            rowKey="id"
            dataSource={apps}
            pagination={false}
            columns={[
              { title: 'App', dataIndex: 'clientName' },
              {
                title: 'Access',
                dataIndex: 'scopes',
                render: (scopes?: string[]) => accessLabel(writeAvailable, scopes),
              },
              { title: 'Scope', key: 'scope', render: (_, app) => scopeCell(app.scope) },
              {
                title: `Calls (${activityDays} days)`,
                key: 'activity',
                render: (_, app) => activityCell(app.id, app.clientName, app.activity),
              },
              { title: 'Last refreshed', dataIndex: 'lastUsedAt', render: formatDate },
              { title: 'Access ends', dataIndex: 'expiresAt', render: formatDate },
              {
                title: '',
                key: 'actions',
                align: 'right',
                render: (_, app) => (
                  <Popconfirm
                    title={`Disconnect ${app.clientName}?`}
                    description="It loses access immediately."
                    okText="Disconnect"
                    okButtonProps={{ danger: true }}
                    onConfirm={() => revokeApp(app)}
                  >
                    <Button size="small" danger>
                      Disconnect
                    </Button>
                  </Popconfirm>
                ),
              },
            ]}
          />
        </div>
      )}

      <div className="flex flex-col gap-2 border-t border-gray-200 pt-3 dark:border-gray-700">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="text-sm font-semibold text-gray-900 dark:text-gray-50">Access tokens</div>
          <Button type="primary" onClick={openCreate}>
            Create token
          </Button>
        </div>
        {isLoading ? (
          <Spin indicator={<LoadingOutlined spin />} />
        ) : (
          <Table<AccessToken>
            size="small"
            rowKey="id"
            dataSource={tokens}
            pagination={false}
            locale={{ emptyText: 'No active tokens' }}
            columns={[
              { title: 'Name', dataIndex: 'name' },
              {
                title: 'Token',
                dataIndex: 'tokenPrefix',
                render: (v: string) => (
                  <code className="text-xs text-gray-600 dark:text-gray-300">{v}</code>
                ),
              },
              {
                title: 'Access',
                dataIndex: 'scopes',
                render: (scopes?: string[]) => accessLabel(writeAvailable, scopes),
              },
              { title: 'Scope', key: 'scope', render: (_, token) => scopeCell(token.scope) },
              {
                title: `Calls (${activityDays} days)`,
                key: 'activity',
                render: (_, token) => activityCell(token.id, token.name, token.activity),
              },
              { title: 'Last used', dataIndex: 'lastUsedAt', render: formatDate },
              { title: 'Expires', dataIndex: 'expiresAt', render: formatDate },
              {
                title: '',
                key: 'actions',
                align: 'right',
                render: (_, token) => (
                  <div className="flex justify-end gap-2">
                    <Button size="small" onClick={() => openEdit(token)}>
                      Edit
                    </Button>
                    <Popconfirm
                      title={`Revoke "${token.name}"?`}
                      description="Assistants using it stop working immediately."
                      okText="Revoke"
                      okButtonProps={{ danger: true }}
                      onConfirm={() => revoke(token)}
                    >
                      <Button size="small" danger>
                        Revoke
                      </Button>
                    </Popconfirm>
                  </div>
                ),
              },
            ]}
          />
        )}
      </div>

      <Modal
        title="Create access token"
        open={isCreateOpen}
        onCancel={() => setCreateOpen(false)}
        onOk={create}
        okText="Create"
        confirmLoading={isCreating}
      >
        <div className="mb-1 pt-1 text-xs font-medium text-gray-500 dark:text-gray-400">Name</div>
        <Input
          placeholder="Claude Code on my laptop"
          value={name}
          maxLength={100}
          onChange={(e) => setName(e.target.value)}
          onPressEnter={create}
        />

        <div className="mt-3 mb-1 text-xs font-medium text-gray-500 dark:text-gray-400">
          Expires after
        </div>
        <Select
          className="w-full"
          value={expiresInDays}
          options={EXPIRY_OPTIONS}
          onChange={setExpiresInDays}
        />

        <div className="mt-3">
          <TokenScopeFields
            value={scope}
            onChange={setScope}
            toolsets={toolsets}
            sites={scopeOptions.sites}
            projects={scopeOptions.projects}
            isLoading={scopeOptions.isLoading}
          />
        </div>

        {writeAvailable && (
          <div className="mt-3 rounded-lg border border-gray-200 p-3 dark:border-gray-700">
            <Checkbox checked={allowWrite} onChange={(e) => setAllowWrite(e.target.checked)}>
              <span className="text-sm text-gray-800 dark:text-gray-100">
                Also allow changes (write access)
              </span>
            </Checkbox>
            <div className="mt-1 text-xs text-gray-500 dark:text-gray-400">
              Lets the assistant create and end alert silences (up to 4 hours), create dashboards
              and add panels. It can&apos;t delete anything; each change is confirmed and recorded
              in the audit log.
              {!mfaEnabled &&
                ' Needs two-factor authentication: turn it on under Profile first, unless you signed in through a provider that enforces it.'}
            </div>
          </div>
        )}

        {mfaEnabled && (
          <>
            <div className="mt-3 mb-1 text-xs font-medium text-gray-500 dark:text-gray-400">
              Authenticator code
            </div>
            <Input
              placeholder="000000"
              inputMode="numeric"
              maxLength={6}
              value={mfaCode}
              onChange={(e) => setMfaCode(e.target.value.replace(/\D/g, '').slice(0, 6))}
              onPressEnter={create}
              className="!font-mono"
            />
          </>
        )}

        {createError && <Alert className="mt-3" type="error" message={createError} showIcon />}
      </Modal>

      <Modal
        title={editing ? `Edit "${editing.name}"` : 'Edit token'}
        open={editing !== null}
        onCancel={() => setEditing(null)}
        onOk={saveEdit}
        okText="Save"
        confirmLoading={isSaving}
      >
        <TokenScopeFields
          value={editScope}
          onChange={setEditScope}
          toolsets={toolsets}
          sites={scopeOptions.sites}
          projects={scopeOptions.projects}
          isLoading={scopeOptions.isLoading}
          offerWrite={!!editing?.scopes.includes(MCP_WRITE_SCOPE) && writeAvailable}
        />
        {mfaEnabled && (
          <>
            <div className="mt-3 mb-1 text-xs font-medium text-gray-500 dark:text-gray-400">
              Authenticator code
            </div>
            <Input
              placeholder="000000"
              inputMode="numeric"
              maxLength={6}
              value={editMfaCode}
              onChange={(e) => setEditMfaCode(e.target.value.replace(/\D/g, '').slice(0, 6))}
              onPressEnter={saveEdit}
              className="!font-mono"
            />
          </>
        )}
        {editError && <Alert className="mt-3" type="error" message={editError} showIcon />}
      </Modal>

      <Modal
        title={activityOf ? `Recent calls: ${activityOf.name}` : 'Recent calls'}
        open={activityOf !== null}
        onCancel={() => setActivityOf(null)}
        footer={<Button onClick={() => setActivityOf(null)}>Close</Button>}
        width={760}
      >
        <div className="mb-2 text-xs text-gray-500 dark:text-gray-400">
          The newest 50 calls. Arguments are never stored, only which tool, site and project.
        </div>
        <Table<TokenCall>
          size="small"
          rowKey={(call) => `${call.createdAt}-${call.name}`}
          dataSource={calls}
          loading={isActivityLoading}
          pagination={false}
          scroll={{ x: true }}
          locale={{ emptyText: 'No calls yet' }}
          columns={[
            { title: 'Time', dataIndex: 'createdAt', render: formatTime },
            {
              title: 'Tool',
              dataIndex: 'name',
              render: (value: string, call) => (
                <code className="text-xs text-gray-700 dark:text-gray-200">
                  {call.kind === 'tool' ? value : `${call.kind}: ${value}`}
                </code>
              ),
            },
            ...(IS_CONTROL_PLANE ? [{ title: 'Site', dataIndex: 'site' }] : []),
            {
              title: 'Project',
              dataIndex: 'project',
              render: (value?: string) =>
                value
                  ? (scopeOptions.projects.find((project) => project.id === value)?.name ?? value)
                  : '',
            },
            {
              title: 'Outcome',
              dataIndex: 'outcome',
              render: (value: TokenCall['outcome'], call) => (
                <Tag color={OUTCOME_COLOR[value]}>
                  {value}
                  {call.status ? ` (${call.status})` : ''}
                </Tag>
              ),
            },
          ]}
        />
      </Modal>

      <Modal
        title="Token created"
        open={createdToken !== null}
        onCancel={() => setCreatedToken(null)}
        footer={
          <Button type="primary" onClick={() => setCreatedToken(null)}>
            Done
          </Button>
        }
        width={680}
      >
        {createdToken && (
          <>
            <Alert
              type="warning"
              showIcon
              message="Copy it now - it won't be shown again."
              className="mb-3"
            />
            <Typography.Paragraph
              copyable={{ text: createdToken }}
              className="rounded-xl border border-gray-200 bg-gray-50 p-3 dark:border-gray-700 dark:bg-gray-900"
            >
              <code className="break-all">{createdToken}</code>
            </Typography.Paragraph>

            <div className="mt-4 mb-1 text-xs font-medium text-gray-500 dark:text-gray-400">
              Claude Code
            </div>
            <Typography.Paragraph copyable={{ text: claudeCodeCommand(createdToken) }}>
              <pre className="rounded-xl border border-gray-200 bg-gray-50 p-3 text-xs break-all whitespace-pre-wrap dark:border-gray-700 dark:bg-gray-900">
                {claudeCodeCommand(createdToken)}
              </pre>
            </Typography.Paragraph>

            <div className="mb-1 text-xs font-medium text-gray-500 dark:text-gray-400">
              Cursor and other clients (mcp.json)
            </div>
            <Typography.Paragraph copyable={{ text: jsonConfig(createdToken) }}>
              <pre className="rounded-xl border border-gray-200 bg-gray-50 p-3 text-xs dark:border-gray-700 dark:bg-gray-900">
                {jsonConfig(createdToken)}
              </pre>
            </Typography.Paragraph>
          </>
        )}
      </Modal>
    </div>
  );
};
