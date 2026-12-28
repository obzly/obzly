import { describe, expect, it } from 'vitest';

import { endpointPortHint } from './endpointHint';

const UI = 'http://obzly.example.com';

describe('endpointPortHint', () => {
  it.each([
    'http://obzly.obzly.svc.cluster.local',
    ' http://obzly.obzly.svc/ ',
    'HTTP://192.0.2.10',
    'http://[2001:db8::1]',
  ])('Test_EndpointPortHint_WhenHttpWithoutPort_NamesPort4005 (%s)', (endpoint) => {
    expect(endpointPortHint(endpoint, UI)).toContain(':4005');
  });

  it('Test_EndpointPortHint_KeepsTheTypedHost', () => {
    expect(endpointPortHint('http://obzly.obzly.svc/', UI)).toContain(
      'use http://obzly.obzly.svc:4005 ',
    );
  });

  it.each([
    '',
    'http://',
    'obzly.example.com',
    'https://obzly.example.com',
    'http://obzly.obzly.svc:4005',
    'http://obzly.obzly.svc:4005/',
    'http://obzly.internal.example.com:80',
    'http://[2001:db8::1]:4005',
    'http://obzly.example.com',
    'http://obzly.example.com/',
  ])('Test_EndpointPortHint_WhenNothingToAdd_ReturnsNothing (%s)', (endpoint) => {
    expect(endpointPortHint(endpoint, UI)).toBeUndefined();
  });
});
