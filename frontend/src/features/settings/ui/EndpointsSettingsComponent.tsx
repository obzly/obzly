import { type JSX, useEffect, useState } from 'react';

import {
  CONTROL_PLANE_URL,
  IS_CONTROL_PLANE,
  getApplicationServer,
  getOAuthRedirectUri,
} from '../../../constants';
import { type SiteAdmin, sitesApi } from '../../../entity/sites';
import { settingsApi } from '../../../entity/users';
import { Card } from '../../../shared/ui/v2';
import { EndpointGroupCard, platformEndpoints, siteEndpoints } from '../../endpoints';

/** The addresses of this deployment itself, and on a control plane those of its Sites. */
export const EndpointsSettingsComponent = (): JSX.Element => {
  const [sites, setSites] = useState<SiteAdmin[]>([]);
  const [sitesError, setSitesError] = useState('');
  const [rumHost, setRumHost] = useState<string>();
  const origin = new URL(getApplicationServer()).origin;

  useEffect(() => {
    if (!IS_CONTROL_PLANE) return;
    let cancelled = false;
    sitesApi
      .listSitesAdmin()
      .then((result) => !cancelled && setSites(result))
      .catch((e: Error) => !cancelled && setSitesError(e.message));
    settingsApi
      .getSettings()
      .then((settings) => !cancelled && setRumHost(settings.rumPublicHost))
      .catch(() => {
        // The control plane's own address works too.
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const groups = platformEndpoints({
    origin,
    ssoRedirectUri: getOAuthRedirectUri(),
    role: IS_CONTROL_PLANE ? 'control-plane' : CONTROL_PLANE_URL ? 'site' : 'standalone',
  });

  return (
    <>
      <Card
        title="Endpoints"
        subtitle={`The addresses of this ${
          IS_CONTROL_PLANE ? 'control plane' : 'Obzly'
        }, from the one you have it open on. Those for collectors, Grafana and websites are in each project's settings, under Endpoints.`}
      />
      {groups.map((group) => (
        <EndpointGroupCard key={group.key} group={group} />
      ))}
      {sitesError && (
        <Card title="Sites">
          <p className="m-0 text-[13px] text-[var(--v2-red)]">
            Couldn&apos;t load the Sites: {sitesError}
          </p>
        </Card>
      )}
      {sites
        .filter((site) => site.enabled)
        .map((site) => (
          <EndpointGroupCard
            key={site.id}
            group={siteEndpoints(
              { ...site, name: `Site: ${site.displayName || site.name || site.id}` },
              origin,
              rumHost ? `https://${rumHost}` : origin,
            )}
          />
        ))}
    </>
  );
};
