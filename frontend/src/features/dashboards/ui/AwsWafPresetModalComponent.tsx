import { DownOutlined, LoadingOutlined } from '@ant-design/icons';
import { AutoComplete, Input, Modal, Radio, Spin } from 'antd';
import React, { useEffect, useRef, useState } from 'react';

import { DEFAULT_WAF_SERVICE, type WafService } from '../lib/awsWafTemplate';
import {
  type FoundWafServices,
  findWafServices,
  suggestedWafService,
  wafDashboardTitle,
  wafServiceProblem,
} from '../lib/wafServices';

// A name can be typed meanwhile, so a slow lookup isn't worth more of the Site's time.
const LOOKUP_TIMEOUT_MS = 15_000;

interface Props {
  projectId: string;
  onCreate: (choice: { service: WafService; title: string }) => Promise<void>;
  onCancel: () => void;
}

type Lookup = { state: 'loading' | 'failed' } | { state: 'done'; found: FoundWafServices };

const fieldLabel = 'mb-1 block text-sm font-medium text-gray-700 dark:text-gray-200';

/** Asks which service the WAF logs have before the AWS WAF preset is created. */
export const AwsWafPresetModalComponent = ({
  projectId,
  onCreate,
  onCancel,
}: Props): React.JSX.Element => {
  const [lookup, setLookup] = useState<Lookup>({ state: 'loading' });
  const [service, setService] = useState('');
  const [isAll, setIsAll] = useState(false);
  // Follows the service until someone types their own.
  const [title, setTitle] = useState<string | null>(null);
  const [isCreating, setIsCreating] = useState(false);
  const isTyped = useRef(false);

  useEffect(() => {
    const abort = new AbortController();
    let closed = false;
    const timer = setTimeout(() => abort.abort(), LOOKUP_TIMEOUT_MS);
    const finish = (result: Lookup, found: string[]) => {
      if (closed) return;
      setLookup(result);
      if (!isTyped.current) setService(suggestedWafService(found));
    };
    findWafServices(projectId, abort.signal)
      .then((found) => finish({ state: 'done', found }, found.services))
      .catch(() => finish({ state: 'failed' }, []))
      .finally(() => clearTimeout(timer));
    return () => {
      closed = true;
      clearTimeout(timer);
      abort.abort();
    };
  }, [projectId]);

  const found = lookup.state === 'done' ? lookup.found.services : [];
  const isPartial = lookup.state === 'done' && lookup.found.isPartial;
  // After a failed or partial lookup nobody knows how many there are.
  const offersAll = found.length > 1 || isPartial || lookup.state === 'failed';
  const chosen: WafService = isAll ? null : service.trim();
  const problem = chosen === null ? null : wafServiceProblem(chosen);
  const shownTitle = title ?? wafDashboardTitle(chosen);

  const handleCreate = async () => {
    setIsCreating(true);
    try {
      await onCreate({ service: chosen, title: shownTitle.trim() });
    } finally {
      setIsCreating(false);
    }
  };

  const lookupText =
    lookup.state === 'loading' ? (
      <>
        <Spin size="small" indicator={<LoadingOutlined spin />} /> Looking for WAF logs…
      </>
    ) : lookup.state === 'failed' ? (
      `Couldn’t look for WAF logs. Type the service name your collector sends, usually ${DEFAULT_WAF_SERVICE}.`
    ) : found.length === 0 ? (
      `No WAF logs in the last 24 hours. Type the service name your collector sends, usually ${DEFAULT_WAF_SERVICE}.`
    ) : isPartial ? (
      'Only the newest WAF logs of the last 24 hours were read, so services may be missing. You can also type a name.'
    ) : found.length === 1 ? (
      'The only service with recent WAF logs. You can also type another name.'
    ) : (
      `${found.length} services have WAF logs. Choose one from the list, or type another name.`
    );

  return (
    <Modal
      open
      title="Create the AWS WAF dashboard"
      okText="Create dashboard"
      onOk={handleCreate}
      okButtonProps={{ disabled: problem !== null || !shownTitle.trim() }}
      confirmLoading={isCreating}
      onCancel={onCancel}
      width={520}
    >
      <div className="flex flex-col gap-4 pt-1">
        {offersAll && (
          <Radio.Group
            aria-label="Which WAF logs"
            value={isAll}
            onChange={(e) => setIsAll(e.target.value as boolean)}
            options={[
              { value: false, label: 'One service' },
              { value: true, label: 'All WAF logs' },
            ]}
          />
        )}

        {!isAll && (
          <div>
            <label className={fieldLabel} htmlFor="waf-service">
              Service name of the WAF logs
            </label>
            <AutoComplete
              id="waf-service"
              className="w-full"
              suffixIcon={found.length > 0 ? <DownOutlined /> : undefined}
              value={service}
              onChange={(value) => {
                isTyped.current = true;
                setService(value);
              }}
              options={found.map((value) => ({ value }))}
              placeholder={lookup.state === 'loading' ? undefined : 'Choose or type a service name'}
              status={problem && service ? 'error' : undefined}
            />
            <div className="mt-1 text-xs text-gray-500 dark:text-gray-300" aria-live="polite">
              {problem && service ? problem : lookupText}
            </div>
          </div>
        )}
        {isAll && (
          <div className="text-xs text-gray-500 dark:text-gray-300">
            Every log with a web ACL, whatever its service name.
          </div>
        )}

        <div>
          <label className={fieldLabel} htmlFor="waf-title">
            Dashboard title
          </label>
          <Input
            id="waf-title"
            value={shownTitle}
            maxLength={255}
            onChange={(e) => setTitle(e.target.value)}
          />
        </div>

        <p className="m-0 text-xs text-gray-500 dark:text-gray-300">
          The dashboard has a dropdown to show one web ACL. AWS WAF dashboards you already have stay
          as they are: create the preset again to get the dropdown.
        </p>
      </div>
    </Modal>
  );
};
