// Model files only: the entity index pulls in the API client.
import type { ApiKey } from '../../../entity/api-keys/model/ApiKey';
import { ApiKeyScope } from '../../../entity/api-keys/model/ApiKeyScope';

/** Scopes a key may add to ingest, which every key has. */
export const OPTIONAL_SCOPES: ApiKeyScope[] = [
  ApiKeyScope.CLOUD,
  ApiKeyScope.READ,
  ApiKeyScope.RELAY,
];

export const SCOPE_LABELS: Record<ApiKeyScope, string> = {
  [ApiKeyScope.INGEST]: 'Ingest',
  [ApiKeyScope.CLOUD]: 'Cloud data',
  [ApiKeyScope.READ]: 'Read metrics and traces',
  [ApiKeyScope.RELAY]: 'Send via control plane',
};

/** Who the scope is for, shown in the create dialog. */
export const SCOPE_USES: Record<ApiKeyScope, string> = {
  [ApiKeyScope.INGEST]: 'collectors and SDKs',
  [ApiKeyScope.CLOUD]: 'cloud probe',
  [ApiKeyScope.READ]: 'Grafana',
  [ApiKeyScope.RELAY]: "senders that can't reach the Site",
};

export const SCOPE_HINTS: Record<ApiKeyScope, string> = {
  [ApiKeyScope.INGEST]: 'Sends logs, metrics and traces.',
  [ApiKeyScope.CLOUD]:
    'Lets a cloud probe post cost, advice and posture data, which replaces what is stored. Only for the key a cloud connection uses.',
  [ApiKeyScope.READ]:
    "Can read all of this project's metrics and traces through the Prometheus and Jaeger APIs, e.g. from Grafana. Use a dedicated key, not a collector's.",
  [ApiKeyScope.RELAY]:
    "Lets OTLP sent to the control plane's relay reach this Site, for senders such as Claude Code that can't reach it directly. The Site must have the relay turned on.",
};

export const hasScope = (key: Pick<ApiKey, 'scopes'>, scope: ApiKeyScope): boolean =>
  (key.scopes ?? []).includes(scope);

/** Display order, ingest first; a key listed without scopes (an old backend) still ingests. */
export const orderedScopes = (scopes: ApiKeyScope[] | undefined): ApiKeyScope[] =>
  Object.values(ApiKeyScope).filter(
    (scope) => scope === ApiKeyScope.INGEST || (scopes ?? []).includes(scope),
  );

/** The scopes a key holds after turning scope on or off, as the backend lists them. */
export const withScope = (
  scopes: ApiKeyScope[] | undefined,
  scope: ApiKeyScope,
  on: boolean,
): ApiKeyScope[] =>
  orderedScopes([...(scopes ?? []).filter((item) => item !== scope), ...(on ? [scope] : [])]);

/** What to send for scopes; ingest is implicit. */
export const requestScopes = (scopes: ApiKeyScope[] | undefined): ApiKeyScope[] =>
  orderedScopes(scopes).filter((scope) => scope !== ApiKeyScope.INGEST);
