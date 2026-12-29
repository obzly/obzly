import { Button, Input } from 'antd';
import { type JSX, useEffect, useRef, useState } from 'react';

import {
  CONTROL_PLANE_URL,
  IS_CONTROL_PLANE,
  SITE_ID,
  getApplicationServer,
} from '../../../constants';
import type { ProjectResponse } from '../../../entity/projects';
import { type Site, sitesApi } from '../../../entity/sites';
import { Card } from '../../../shared/ui/v2';
import {
  ADDRESS_PLACEHOLDER,
  EndpointGroupCard,
  normalizeAddress,
  projectEndpoints,
} from '../../endpoints';
import { readSiteEndpoint, rememberSiteEndpoint } from '../lib/siteEndpoint';
import { ProjectPageShell } from './ProjectPageShell';
import { endpointPortHint } from './dataSources/endpointHint';

interface Props {
  projectResponse: ProjectResponse;
  contentHeight: number;
  embedded?: boolean;
  /** The selected Site, on a control plane. */
  site?: Site;
  /** Admins of the control plane may read the Site's registered address. */
  isCentralAdmin?: boolean;
  /** This deployment's host name for website visitors (RUM_PUBLIC_HOSTS). */
  rumHost?: string;
  onOpenApiKeys: () => void;
  onOpenDataSources: () => void;
}

/** Every address data sources, Grafana, websites and AI assistants need for this project. */
export const ProjectEndpointsComponent = ({
  projectResponse,
  contentHeight,
  embedded,
  site,
  isCentralAdmin,
  rumHost,
  onOpenApiKeys,
  onOpenDataSources,
}: Props): JSX.Element => {
  const [address, setAddress] = useState(readSiteEndpoint);
  // The registered address is only a suggestion: saved once someone changes it.
  const edited = useRef(false);
  const uiOrigin = new URL(getApplicationServer()).origin;

  // Another Site was picked, or a first visit: start from the registered address.
  useEffect(() => {
    edited.current = false;
    const remembered = readSiteEndpoint();
    setAddress(remembered);
    if (!IS_CONTROL_PLANE || remembered || !isCentralAdmin || !site?.id) return;
    let cancelled = false;
    sitesApi
      .listSitesAdmin()
      .then((sites) => {
        const registered = sites.find((item) => item.id === site.id)?.apiUrl;
        if (!cancelled && registered) setAddress((typed) => typed || registered);
      })
      .catch(() => {
        // The address can still be typed.
      });
    return () => {
      cancelled = true;
    };
  }, [site?.id, isCentralAdmin]);

  const normalized = normalizeAddress(address);
  const isControlPlaneAddress = IS_CONTROL_PLANE && normalized === uiOrigin;
  const usable = isControlPlaneAddress ? undefined : normalized;

  const controlPlaneUrl = normalizeAddress(CONTROL_PLANE_URL);
  const controlPlane = IS_CONTROL_PLANE
    ? site && {
        address: uiOrigin,
        siteId: site.id,
        ingestRelay: !!site.ingestRelay,
        rumRelay: !!site.rumRelay,
      }
    : controlPlaneUrl && SITE_ID
      ? { address: controlPlaneUrl, siteId: SITE_ID }
      : undefined;

  const groups = projectEndpoints({
    projectId: projectResponse.id,
    address: usable ?? ADDRESS_PLACEHOLDER,
    uiOrigin,
    controlPlane,
    rumAddress:
      rumHost && (IS_CONTROL_PLANE || !controlPlane)
        ? `https://${rumHost}`
        : (controlPlane?.address ?? uiOrigin),
  });

  const problem = isControlPlaneAddress
    ? "That's the control plane's own address, which takes no telemetry. Enter the Site's."
    : address.trim() && !normalized
      ? 'Enter an address like https://obzly.example.com, without a query or password.'
      : undefined;
  const portHint = usable && endpointPortHint(address, window.origin);

  const groupUsesAddress = (key: string) => key === 'send' || key === 'read';

  return (
    <ProjectPageShell
      embedded={embedded}
      contentHeight={contentHeight}
      title="Endpoints"
      subtitle={projectResponse.name}
    >
      <Card
        title="Endpoints"
        subtitle="The addresses to send this project's data to and to read it from. Data sources generates complete configs with them."
        extra={
          <>
            <Button onClick={onOpenApiKeys}>API keys</Button>
            <Button onClick={onOpenDataSources}>Data sources</Button>
          </>
        }
      >
        <label
          htmlFor="endpoints-address"
          className="mb-1 block text-sm font-medium text-gray-700 dark:text-gray-200"
        >
          {IS_CONTROL_PLANE ? "This Site's address" : "Obzly's address"}
        </label>
        <Input
          id="endpoints-address"
          value={address}
          status={problem ? 'error' : undefined}
          placeholder={ADDRESS_PLACEHOLDER}
          onChange={(e) => {
            edited.current = true;
            setAddress(e.target.value);
          }}
          onBlur={() => {
            // Emptied: forgotten.
            if (edited.current && (usable || !address.trim())) rememberSiteEndpoint(usable ?? '');
          }}
        />
        <div
          className={`mt-1 text-xs ${
            problem
              ? 'text-[var(--v2-red)]'
              : portHint
                ? 'text-amber-600 dark:text-amber-400'
                : 'text-gray-500 dark:text-gray-400'
          }`}
        >
          {problem ??
            portHint ??
            `As your collectors and tools reach it: inside a cluster or a private network it can differ from the one you use. Changing it changes no setting${
              IS_CONTROL_PLANE ? ', but this browser remembers it, for Data sources too' : ''
            }.`}
        </div>
      </Card>

      {groups.map((group) => (
        <EndpointGroupCard
          key={group.key}
          group={group}
          incomplete={!usable && groupUsesAddress(group.key)}
        />
      ))}
    </ProjectPageShell>
  );
};
