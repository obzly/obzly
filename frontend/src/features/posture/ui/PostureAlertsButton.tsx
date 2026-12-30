import { BellOutlined } from '@ant-design/icons';
import { App, Button, Modal, Select } from 'antd';
import { useEffect, useState } from 'react';

import { type ProjectChannel, costApi } from '../../../entity/cost';
import { type PostureAlertSettings, postureApi } from '../../../entity/posture';
import { type ProjectResponse, projectApi, splitSystemProject } from '../../../entity/projects';
import { type CostSite, loadCurrent } from '../../cost';

// Where new and reopened findings are sent: per project, on its Site.
export const PostureAlertsButton = ({ sites }: { sites: CostSite[] }) => {
  const { message } = App.useApp();
  const [open, setOpen] = useState(false);
  const [siteId, setSiteId] = useState(sites[0]?.siteId ?? '');
  const [projects, setProjects] = useState<ProjectResponse[]>([]);
  const [projectId, setProjectId] = useState<string>();
  const [channels, setChannels] = useState<ProjectChannel[]>([]);
  // Undefined until the selected project's have loaded: only those may be saved.
  const [settings, setSettings] = useState<PostureAlertSettings>();
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    if (!open) return;
    setProjects([]);
    setProjectId(undefined);
    return loadCurrent(
      () => (siteId ? projectApi.getProjectsOnSite(siteId) : projectApi.getProjects()),
      {
        loaded: (response) => {
          const regular = splitSystemProject(response.projects).regular;
          setProjects(regular);
          setProjectId(regular[0]?.id);
        },
        failed: (reason) => message.error(reason.message),
      },
    );
  }, [open, siteId, message]);

  useEffect(() => {
    setChannels([]);
    setSettings(undefined);
    if (!open || !projectId) return;
    return loadCurrent(
      () =>
        Promise.all([
          costApi.channels(siteId, projectId),
          postureApi.alertSettings(siteId, projectId),
        ]),
      {
        loaded: ([channelList, current]) => {
          setChannels(channelList);
          setSettings(current);
        },
        failed: (reason) => message.error(reason.message),
      },
    );
  }, [open, siteId, projectId, message]);

  const save = async () => {
    if (!projectId || !settings) return;
    setSaving(true);
    try {
      const saved = await postureApi.updateAlertSettings(siteId, projectId, settings);
      message.success(saved.channelIds.length ? 'Posture alerts on' : 'Posture alerts off');
      setOpen(false);
    } catch (reason) {
      message.error((reason as Error).message);
    } finally {
      setSaving(false);
    }
  };

  return (
    <>
      <Button icon={<BellOutlined />} onClick={() => setOpen(true)}>
        Alerts
      </Button>
      <Modal
        open={open}
        title="Posture alerts"
        okText="Save"
        confirmLoading={saving}
        okButtonProps={{ disabled: !settings }}
        onOk={save}
        onCancel={() => setOpen(false)}
      >
        <div className="flex flex-col gap-3">
          <span className="text-sm text-gray-500 dark:text-gray-400">
            A finding alerts once when it opens or reopens; suppressed findings never do. The same
            channels hear when a connection can&apos;t be read: it needs a permission, or was not
            refreshed for 3 days. Alerts belong to the project the connection delivers findings to.
          </span>
          {sites.length > 1 && (
            <Select
              value={siteId}
              onChange={setSiteId}
              disabled={saving}
              options={sites.map((site) => ({ value: site.siteId, label: site.siteName }))}
            />
          )}
          <Select
            placeholder="Project"
            value={projectId}
            onChange={setProjectId}
            disabled={saving}
            options={projects.map((project) => ({ value: project.id, label: project.name }))}
          />
          <Select
            value={settings?.minSeverity}
            disabled={!settings}
            placeholder="Severity"
            onChange={(minSeverity: PostureAlertSettings['minSeverity']) =>
              setSettings((current) => current && { ...current, minSeverity })
            }
            options={[
              { value: 'critical', label: 'Critical only' },
              { value: 'high', label: 'High and critical' },
              { value: 'medium', label: 'Medium and above' },
              { value: 'low', label: 'Low and above' },
            ]}
          />
          <Select
            mode="multiple"
            allowClear
            placeholder="No channel (alerts off)"
            value={settings?.channelIds}
            disabled={!settings}
            onChange={(channelIds: string[]) =>
              setSettings((current) => current && { ...current, channelIds })
            }
            options={channels.map((channel) => ({
              value: channel.id,
              label: `${channel.name} (${channel.kind})`,
            }))}
            notFoundContent="The project has no notification channels"
          />
        </div>
      </Modal>
    </>
  );
};
