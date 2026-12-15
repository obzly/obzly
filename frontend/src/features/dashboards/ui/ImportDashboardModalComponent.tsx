import { UploadOutlined } from '@ant-design/icons';
import { Alert, App, Button, Input, Modal, Select, Upload } from 'antd';
import React, { useState } from 'react';

import {
  type Dashboard,
  type DashboardImportFormat,
  dashboardApi,
} from '../../../entity/dashboards';
import { detectImportFormat } from '../lib/dashboardExport';

const { TextArea } = Input;

interface Props {
  projectId: string;
  onImported: (dashboard: Dashboard) => void;
  onCancel: () => void;
}

export const ImportDashboardModalComponent = ({
  projectId,
  onImported,
  onCancel,
}: Props): React.JSX.Element => {
  const { message } = App.useApp();
  const [format, setFormat] = useState<DashboardImportFormat>('obzly');
  const [json, setJson] = useState('');
  const [isImporting, setIsImporting] = useState(false);

  // A pasted or chosen export that names its format picks it.
  const handleJsonChange = (value: string) => {
    setJson(value);
    const detected = detectImportFormat(value);
    if (detected) setFormat(detected);
  };

  const handleFile = (file: File) => {
    file
      .text()
      .then(handleJsonChange)
      .catch(() => message.error(`Couldn't read ${file.name}`));
    // Read here; nothing is uploaded.
    return false;
  };

  const handleImport = async () => {
    if (!json.trim()) {
      message.error('Paste the dashboard JSON or choose its file first');
      return;
    }

    setIsImporting(true);
    try {
      const response = await dashboardApi.importDashboard(projectId, { format, json });
      for (const warning of response.warnings ?? []) {
        message.warning(warning, 6);
      }
      onImported(response.dashboard);
    } catch (e) {
      message.error((e as Error).message);
    } finally {
      setIsImporting(false);
    }
  };

  return (
    <Modal
      open
      title="Import dashboard"
      onCancel={onCancel}
      onOk={handleImport}
      okText="Import"
      confirmLoading={isImporting}
      width={640}
      destroyOnHidden
    >
      <div className="space-y-4">
        {format === 'obzly' ? (
          <Alert
            type="info"
            showIcon
            message="Everything comes across"
            description="Tabs, panels with their queries, layout and variables are imported as they were exported. The fields the panels use must exist in this project too."
          />
        ) : (
          <Alert
            type="info"
            showIcon
            message="Layout comes across, queries don't"
            description="Panel titles, chart types, and grid layout are imported. Query languages differ between tools, so each panel's query is left empty - edit it afterward to add one."
          />
        )}

        <div>
          <label className="mb-1 block text-sm font-medium text-gray-700 dark:text-gray-200">
            Source
          </label>
          <Select
            value={format}
            onChange={setFormat}
            className="w-64"
            options={[
              { value: 'obzly', label: 'Obzly dashboard JSON (Export)' },
              { value: 'grafana', label: 'Grafana dashboard JSON' },
              { value: 'openobserve', label: 'OpenObserve dashboard JSON' },
            ]}
          />
        </div>

        <div>
          <div className="mb-1 flex items-center justify-between gap-2">
            <label className="text-sm font-medium text-gray-700 dark:text-gray-200">
              Dashboard JSON
            </label>
            <Upload
              accept=".json,application/json"
              showUploadList={false}
              beforeUpload={handleFile}
            >
              <Button size="small" icon={<UploadOutlined />}>
                Choose file
              </Button>
            </Upload>
          </div>
          <TextArea
            value={json}
            onChange={(e) => handleJsonChange(e.target.value)}
            rows={12}
            placeholder="Paste the exported dashboard JSON here, or choose its file"
            className="font-mono text-xs"
          />
        </div>
      </div>
    </Modal>
  );
};
