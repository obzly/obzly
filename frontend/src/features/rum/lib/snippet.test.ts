import { beforeEach, describe, expect, it, vi } from 'vitest';

const load = async (config: Record<string, string>, origin = 'https://obzly.example.com') => {
  vi.resetModules();
  vi.stubGlobal('window', { location: { origin }, __RUNTIME_CONFIG__: config });
  return import('./snippet');
};

describe('install snippet', () => {
  beforeEach(() => vi.unstubAllGlobals());

  it('names the Site on a control plane', async () => {
    const { snippetTarget, installSnippet } = await load({ MODE: 'control-plane' });
    expect(installSnippet(snippetTarget('us-east'), 'obz_rum_EXAMPLE')).toBe(
      '<script async src="https://obzly.example.com/rum/v1/obzly-rum.js"\n' +
        '  crossorigin="anonymous"\n' +
        '  data-site="us-east"\n' +
        '  data-key="obz_rum_EXAMPLE"></script>',
    );
  });

  it('has no Site on a single install, and keeps an unusual port', async () => {
    const { snippetTarget, installSnippet } = await load({}, 'http://localhost:4005');
    expect(installSnippet(snippetTarget(), 'obz_rum_EXAMPLE')).toBe(
      '<script async src="http://localhost:4005/rum/v1/obzly-rum.js"\n' +
        '  crossorigin="anonymous"\n' +
        '  data-key="obz_rum_EXAMPLE"></script>',
    );
  });

  it("points at the control plane from a Site's own pages", async () => {
    const { snippetTarget } = await load({
      MODE: 'site',
      CONTROL_PLANE_URL: 'https://obzly.example.com/',
      SITE_ID: 'us-east',
    });
    expect(snippetTarget()).toEqual({ address: 'https://obzly.example.com', siteId: 'us-east' });
  });

  it("uses the host published to visitors, but not for another deployment's control plane", async () => {
    const plane = await load({ MODE: 'control-plane' });
    const target = plane.snippetTarget('us-east', 'rum.example.com');
    expect(target).toEqual({
      address: 'https://rum.example.com',
      siteId: 'us-east',
      isRumHost: true,
    });
    expect(plane.installSnippet(target, 'obz_rum_EXAMPLE')).toContain(
      'src="https://rum.example.com/rum/v1/obzly-rum.js"',
    );

    const single = await load({});
    expect(single.snippetTarget(undefined, 'rum.example.com').address).toBe(
      'https://rum.example.com',
    );
    expect(single.snippetTarget(undefined, '').address).toBe('https://obzly.example.com');

    const site = await load({
      MODE: 'site',
      CONTROL_PLANE_URL: 'https://obzly.example.com',
      SITE_ID: 'us-east',
    });
    expect(site.snippetTarget(undefined, 'rum.example.com').address).toBe(
      'https://obzly.example.com',
    );
  });

  it('escapes attribute values', async () => {
    const { installSnippet } = await load({});
    expect(installSnippet({ address: 'https://a.example' }, '"><script>')).toContain(
      'data-key="&quot;>&lt;script>"',
    );
  });
});
