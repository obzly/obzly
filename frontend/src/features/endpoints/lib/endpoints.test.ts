import { describe, expect, it } from 'vitest';

import {
  type EndpointGroup,
  normalizeAddress,
  platformEndpoints,
  projectEndpoints,
  siteEndpoints,
} from './endpoints';

const PROJECT = '0b6f3f0e-3d0e-4f7e-9f0c-3f1d5f0a7c11';
const CONTROL_PLANE = 'https://obzly.example.com';
const SITE = 'https://eu.obzly.example.com';

const values = (groups: EndpointGroup[], key: string): string[] =>
  groups.find((group) => group.key === key)?.endpoints.map((endpoint) => endpoint.value) ?? [];

describe('normalizeAddress', () => {
  it.each([
    ['https://obzly.example.com/', 'https://obzly.example.com'],
    [' http://obzly.obzly.svc:4005 ', 'http://obzly.obzly.svc:4005'],
    ['https://example.com/obzly/', 'https://example.com/obzly'],
  ])('accepts %s', (typed, expected) => expect(normalizeAddress(typed)).toBe(expected));

  it.each([
    '',
    'obzly.example.com',
    'ftp://obzly.example.com',
    'https://',
    'https:///x',
    'https://user:secret@obzly.example.com',
    'https://obzly.example.com?api_key=x',
    'https://obzly.example.com#top',
    'https://ob zly.example.com',
    'javascript:alert(1)',
  ])('refuses %s', (typed) => expect(normalizeAddress(typed)).toBeUndefined());
});

describe('projectEndpoints', () => {
  it('lists everything a single install takes and serves at its own address', () => {
    const groups = projectEndpoints({
      projectId: PROJECT,
      address: CONTROL_PLANE,
      uiOrigin: CONTROL_PLANE,
      rumAddress: 'https://rum.example.com',
    });

    expect(groups.map((group) => group.key)).toEqual(['send', 'rum', 'read', 'mcp']);
    expect(values(groups, 'send')).toEqual([
      CONTROL_PLANE,
      `${CONTROL_PLANE}/v1/logs`,
      `${CONTROL_PLANE}/v1/traces`,
      `${CONTROL_PLANE}/v1/metrics`,
      'obzly.example.com:4317',
      `${CONTROL_PLANE}/api/v1/write`,
      `${CONTROL_PLANE}/api/v1/logs/receiving/${PROJECT}`,
    ]);
    expect(values(groups, 'rum')).toEqual([
      'https://rum.example.com/rum/v1/obzly-rum.js',
      'https://rum.example.com/v1/rum',
    ]);
    // Grafana adds /api/v1/query and /api/services itself.
    expect(values(groups, 'read')).toEqual([
      `${CONTROL_PLANE}/api/v1/metrics/${PROJECT}`,
      `${CONTROL_PLANE}/api/v1/jaeger/${PROJECT}`,
    ]);
    expect(values(groups, 'mcp')).toEqual([`${CONTROL_PLANE}/mcp`]);
    expect(groups.some((group) => group.off)).toBe(false);
  });

  it("sends to the Site's address and offers the control plane's relay", () => {
    const groups = projectEndpoints({
      projectId: PROJECT,
      address: SITE,
      uiOrigin: CONTROL_PLANE,
      controlPlane: {
        address: CONTROL_PLANE,
        siteId: 'eu-west-1',
        ingestRelay: true,
        rumRelay: true,
      },
      rumAddress: CONTROL_PLANE,
    });

    expect(values(groups, 'send')[1]).toBe(`${SITE}/v1/logs`);
    expect(values(groups, 'relay')).toEqual([
      `${CONTROL_PLANE}/ingest/eu-west-1`,
      `${CONTROL_PLANE}/ingest/eu-west-1/v1/logs`,
      `${CONTROL_PLANE}/ingest/eu-west-1/v1/traces`,
      `${CONTROL_PLANE}/ingest/eu-west-1/v1/metrics`,
    ]);
    expect(values(groups, 'rum')[1]).toBe(`${CONTROL_PLANE}/ingest/eu-west-1/v1/rum`);
    expect(values(groups, 'read')[0]).toBe(`${SITE}/api/v1/metrics/${PROJECT}`);
    expect(values(groups, 'mcp')).toEqual([`${CONTROL_PLANE}/mcp`]);
    // Personal access tokens belong to the control plane, which the Site doesn't take.
    expect(groups.find((group) => group.key === 'read')?.auth).not.toContain('personal');
  });

  it('says which ways through the control plane are off', () => {
    const controlPlane = { address: CONTROL_PLANE, siteId: 'eu-west-1' };
    const build = (relays: { ingestRelay?: boolean; rumRelay?: boolean }) =>
      projectEndpoints({
        projectId: PROJECT,
        address: SITE,
        uiOrigin: SITE,
        controlPlane: { ...controlPlane, ...relays },
        rumAddress: CONTROL_PLANE,
      })
        .filter((group) => group.off)
        .map((group) => group.key);

    expect(build({ ingestRelay: false, rumRelay: false })).toEqual(['relay', 'rum']);
    expect(build({ ingestRelay: true, rumRelay: false })).toEqual(['rum']);
    // On the Site itself the relay settings aren't known: shown, with a caveat.
    expect(build({})).toEqual([]);
    const onSite = projectEndpoints({
      projectId: PROJECT,
      address: SITE,
      uiOrigin: SITE,
      controlPlane,
      rumAddress: CONTROL_PLANE,
    });
    expect(
      onSite.filter((group) => group.auth?.includes('turned on for this Site')).map((g) => g.key),
    ).toEqual(['relay', 'rum']);
  });

  it('leaves the port and path of the address out of the gRPC target', () => {
    const groups = projectEndpoints({
      projectId: PROJECT,
      address: 'http://192.0.2.10:4005/obzly',
      uiOrigin: CONTROL_PLANE,
      rumAddress: CONTROL_PLANE,
    });
    expect(values(groups, 'send')).toContain('192.0.2.10:4317');
  });
});

describe('platformEndpoints', () => {
  const build = (role: 'control-plane' | 'site' | 'standalone') =>
    platformEndpoints({
      origin: CONTROL_PLANE,
      ssoRedirectUri: `${CONTROL_PLANE}/auth/callback`,
      role,
    });

  it('gives a control plane the addresses of probes and Sites', () => {
    const groups = build('control-plane');
    expect(groups.map((group) => group.key)).toEqual([
      'mcp',
      'probes',
      'sites',
      'identity',
      'health',
    ]);
    expect(values(groups, 'sites')).toContain(`${CONTROL_PLANE}/.well-known/jwks.json`);
    expect(values(groups, 'identity')).toEqual([
      `${CONTROL_PLANE}/auth/callback`,
      `${CONTROL_PLANE}/scim/v2`,
    ]);
  });

  it('leaves SCIM to the control plane on a Site', () => {
    expect(values(build('site'), 'identity')).toEqual([`${CONTROL_PLANE}/auth/callback`]);
    expect(values(build('standalone'), 'identity')).toContain(`${CONTROL_PLANE}/scim/v2`);
  });
});

describe('siteEndpoints', () => {
  const site = { id: 'eu-west-1', name: 'EU West', apiUrl: `${SITE}/` };

  it('lists only the relays that are on', () => {
    expect(siteEndpoints(site, CONTROL_PLANE, CONTROL_PLANE).endpoints.map((e) => e.value)).toEqual(
      [SITE],
    );
    expect(
      siteEndpoints(
        { ...site, ingestRelay: true, rumRelay: true },
        CONTROL_PLANE,
        'https://rum.example.com',
      ).endpoints.map((e) => e.value),
    ).toEqual([
      SITE,
      `${CONTROL_PLANE}/ingest/eu-west-1`,
      'https://rum.example.com/ingest/eu-west-1/v1/rum',
    ]);
  });
});
