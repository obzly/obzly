// Every address something outside Obzly needs, in one place. The paths are the
// backend's routes (cmd/main.go).

export interface Endpoint {
  label: string;
  value: string;
  note?: string;
}

export interface EndpointGroup {
  key: string;
  title: string;
  /** The key or token it needs, as a sentence. */
  auth?: string;
  /** Set when these addresses don't work as things are, and why. */
  off?: string;
  endpoints: Endpoint[];
}

/** Stands in for a Site's address nobody entered yet; never offered for copying. */
export const ADDRESS_PLACEHOLDER = 'https://your-site.example.com';

/** The address without a trailing slash, or undefined when senders can't use it. */
export function normalizeAddress(address: string): string | undefined {
  const value = address.trim().replace(/\/+$/, '');
  if (!/^https?:\/\/[^\s/]/i.test(value)) return undefined;
  try {
    const url = new URL(value);
    if (url.search || url.hash || url.username || url.password) return undefined;
  } catch {
    return undefined;
  }
  return value;
}

const signalEndpoints = (base: string): Endpoint[] => [
  {
    label: 'OpenTelemetry (OTLP/HTTP)',
    value: base,
    note: 'For collectors and SDKs (OTEL_EXPORTER_OTLP_ENDPOINT). They add the paths below.',
  },
  { label: 'Logs', value: `${base}/v1/logs` },
  { label: 'Traces', value: `${base}/v1/traces` },
  { label: 'Metrics', value: `${base}/v1/metrics` },
];

// A Site can't see whether its control plane passes data on to it.
const askControlPlane = ' Only works when it is turned on for this Site in the control plane.';

export interface ProjectEndpointsOptions {
  projectId: string;
  /** Where senders reach the Site or single install. */
  address: string;
  /** Origin the UI is open on: a control plane, a Site or a single install. */
  uiOrigin: string;
  /** This Site behind a control plane, seen from the control plane or from the Site itself. */
  controlPlane?: {
    address: string;
    siteId: string;
    /** Left out where it isn't known: on the Site itself. */
    ingestRelay?: boolean;
    rumRelay?: boolean;
  };
  /** Where visitors' browsers send to (a host of its own, or the control plane). */
  rumAddress: string;
}

export function projectEndpoints(options: ProjectEndpointsOptions): EndpointGroup[] {
  const { projectId, address, uiOrigin, controlPlane, rumAddress } = options;
  const relay = controlPlane && `${controlPlane.address}/ingest/${controlPlane.siteId}`;
  const rumPath = controlPlane ? `/ingest/${controlPlane.siteId}` : '';

  return [
    {
      key: 'send',
      title: 'Send logs, traces and metrics',
      auth: 'Needs a project API key in the X-API-Key header.',
      endpoints: [
        ...signalEndpoints(address),
        {
          label: 'OpenTelemetry (OTLP/gRPC)',
          value: `${new URL(address).hostname}:4317`,
          note:
            'A port of its own that a load balancer may not pass on; OTLP_GRPC_PORT changes it. ' +
            'Not encrypted unless Obzly has a certificate for it.',
        },
        {
          label: 'Prometheus remote write',
          value: `${address}/api/v1/write`,
          note: 'Remote Write 1.0. Also takes the API key as a Bearer token.',
        },
        {
          label: 'Logs as JSON',
          value: `${address}/api/v1/logs/receiving/${projectId}`,
          note: 'POST {"logs": [...]}, for scripts and apps without OpenTelemetry.',
        },
      ],
    },
    ...(controlPlane && relay
      ? [
          {
            key: 'relay',
            title: 'Send through the control plane',
            auth:
              'Needs a project API key with "Send via control plane" on, in the X-API-Key header.' +
              (controlPlane.ingestRelay === undefined ? askControlPlane : ''),
            off:
              controlPlane.ingestRelay === false
                ? 'Off for this Site. The root admin turns it on in Obzly settings, Sites.'
                : undefined,
            endpoints: signalEndpoints(relay),
          },
        ]
      : []),
    {
      key: 'rum',
      title: 'Real users (websites)',
      auth:
        "Needs the web app's public key. Real users has the finished script tag." +
        (controlPlane && controlPlane.rumRelay === undefined ? askControlPlane : ''),
      off:
        controlPlane?.rumRelay === false
          ? 'Off for this Site. The root admin turns it on in Obzly settings, Sites.'
          : undefined,
      endpoints: [
        { label: 'Script', value: `${rumAddress}/rum/v1/obzly-rum.js` },
        {
          label: 'Visitor data',
          value: `${rumAddress}${rumPath}/v1/rum`,
          note: "Visitors' browsers must reach both addresses.",
        },
      ],
    },
    {
      key: 'read',
      title: 'Read data (Grafana and other tools)',
      auth: controlPlane
        ? 'Needs a project API key with "Read metrics and traces" on, as a Bearer token.'
        : 'Needs a personal access token, or a project API key with "Read metrics and traces" on, as a Bearer token.',
      endpoints: [
        {
          label: 'Prometheus data source',
          value: `${address}/api/v1/metrics/${projectId}`,
          note: 'PromQL over the metrics of this project.',
        },
        {
          label: 'Jaeger data source',
          value: `${address}/api/v1/jaeger/${projectId}`,
          note: 'The traces of this project.',
        },
      ],
    },
    mcpGroup(uiOrigin),
  ];
}

const mcpGroup = (origin: string): EndpointGroup => ({
  key: 'mcp',
  title: 'AI assistants (MCP)',
  auth: 'The assistant asks you to sign in, or takes a personal access token from your profile.',
  endpoints: [{ label: 'MCP server', value: `${origin}/mcp` }],
});

export interface PlatformEndpointsOptions {
  /** This control plane, Site or single install. */
  origin: string;
  /** From getOAuthRedirectUri. */
  ssoRedirectUri: string;
  role: 'control-plane' | 'site' | 'standalone';
}

/** The addresses of the deployment itself, for its admins. */
export function platformEndpoints(options: PlatformEndpointsOptions): EndpointGroup[] {
  const { origin, ssoRedirectUri, role } = options;
  return [
    mcpGroup(origin),
    ...(role === 'control-plane'
      ? [
          {
            key: 'probes',
            title: 'Synthetics and cloud probes',
            auth: "Needs the probe's own token (OBZLY_PROBE_TOKEN).",
            endpoints: [
              {
                label: 'Control plane address',
                value: origin,
                note: 'OBZLY_CONTROL_PLANE_URL, or controlPlaneUrl in the Helm chart. Probes also send their results to the destination Site.',
              },
            ],
          },
          {
            key: 'sites',
            title: 'Connecting a Site',
            endpoints: [
              {
                label: 'Issuer',
                value: origin,
                note: "CONTROL_PLANE_ISSUER on each Site. It has to equal this control plane's PUBLIC_URL.",
              },
              {
                label: 'Signing keys (JWKS)',
                value: `${origin}/.well-known/jwks.json`,
                note: 'Each Site fetches this. Set CONTROL_PLANE_JWKS_URL only if it needs another address.',
              },
            ],
          },
        ]
      : []),
    {
      key: 'identity',
      title: 'Sign-in and users',
      endpoints: [
        {
          label: 'Single sign-on redirect URL',
          value: ssoRedirectUri,
          note: 'Add it to the allowed callback URLs of your identity provider.',
        },
        // A Site's users and organizations are managed on its control plane.
        ...(role === 'site'
          ? []
          : [
              {
                label: 'SCIM base URL',
                value: `${origin}/scim/v2`,
                note: 'Needs a SCIM token from Organizations as a Bearer token.',
              },
            ]),
      ],
    },
    {
      key: 'health',
      title: 'Health checks',
      auth: 'Open to anyone who can reach them.',
      endpoints: [
        {
          label: 'Health',
          value: `${origin}/api/v1/system/health`,
          note: 'For uptime monitors: 503 when the database does not answer or the disk is nearly full.',
        },
        {
          label: 'Ready',
          value: `${origin}/api/v1/system/ready`,
          note: 'For load balancers: 503 while this instance shuts down or its disk is nearly full.',
        },
        {
          label: 'Live',
          value: `${origin}/api/v1/system/live`,
          note: 'For restart checks: 200 while the server answers.',
        },
      ],
    },
  ];
}

export interface SiteAddress {
  id: string;
  name: string;
  apiUrl: string;
  ingestRelay?: boolean;
  rumRelay?: boolean;
}

/** One Site as its control plane's admins see it. */
export function siteEndpoints(site: SiteAddress, controlPlane: string, rumAddress: string) {
  const endpoints: Endpoint[] = [
    {
      label: 'Site address',
      value: site.apiUrl.replace(/\/+$/, ''),
      note: 'What the control plane uses to reach the Site. Senders can have another address for it.',
    },
  ];
  if (site.ingestRelay) {
    endpoints.push({
      label: 'Telemetry through the control plane',
      value: `${controlPlane}/ingest/${site.id}`,
    });
  }
  if (site.rumRelay) {
    endpoints.push({
      label: 'Visitor data (Real users)',
      value: `${rumAddress}/ingest/${site.id}/v1/rum`,
    });
  }
  return { key: `site:${site.id}`, title: site.name, endpoints } satisfies EndpointGroup;
}
