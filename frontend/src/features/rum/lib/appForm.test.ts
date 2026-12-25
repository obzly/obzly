import { describe, expect, it } from 'vitest';

import type { RumApp } from '../../../entity/rum';
import { NEW_APP, draftOf, draftProblems, isDirty, requestOf } from './appForm';

const app: RumApp = {
  id: 'a1',
  name: 'contoso-shop',
  publicKey: 'obz_rum_EXAMPLE',
  allowedOrigins: ['https://shop.example.com', 'https://www.example.com'],
  sampleRate: 25,
  rateLimitsEnabled: false,
  dailyLimit: 5000,
  traceEnabled: true,
  traceOrigins: [],
  waitForConsent: true,
  rememberSession: false,
  countryEnabled: false,
  enabled: false,
  createdAt: '2026-12-25T10:00:00Z',
  updatedAt: '2026-12-25T10:00:00Z',
  lastEventAt: null,
  eventsToday: 0,
  bytesToday: 0,
  refusedToday: 0,
};

const valid = { ...NEW_APP, name: 'contoso-shop', sites: 'https://shop.example.com' };

describe('web app form', () => {
  it('starts with the defaults the server uses', () => {
    expect(requestOf({ ...valid, name: ' contoso-shop ' }, true)).toEqual({
      name: 'contoso-shop',
      allowedOrigins: ['https://shop.example.com'],
      sampleRate: 100,
      rateLimitsEnabled: true,
      dailyLimit: 2_000_000,
      traceEnabled: false,
      traceOrigins: [],
      waitForConsent: false,
      rememberSession: true,
      countryEnabled: true,
      enabled: true,
    });
  });

  it('round-trips a stored web app, its on/off state included', () => {
    const { name, allowedOrigins, sampleRate, rateLimitsEnabled, dailyLimit, enabled } = app;
    expect(requestOf(draftOf(app), app.enabled)).toMatchObject({
      name,
      allowedOrigins,
      sampleRate,
      rateLimitsEnabled,
      dailyLimit,
      enabled,
    });
    expect(isDirty(draftOf(app), draftOf(app))).toBe(false);
    expect(isDirty({ ...draftOf(app), waitForConsent: false }, draftOf(app))).toBe(true);
  });

  it('accepts a valid draft', () => {
    expect(draftProblems(valid)).toEqual({});
  });

  it('says what is wrong, per field and per site', () => {
    expect(
      draftProblems({
        ...valid,
        name: ' ',
        sites: 'https://shop.example.com, shop.example.com, https://a.example.com/x',
        traceSites: 'https://*.example.com',
        sampleRate: 0,
        dailyLimit: 999,
      }),
    ).toEqual({
      name: ['Give it a name'],
      sites: [
        'shop.example.com: Start it with https://',
        'https://a.example.com/x: Leave out everything after the host name',
      ],
      traceSites: ['https://*.example.com: Name each address in full, without *'],
      sampleRate: ['A whole number from 1 to 100'],
      dailyLimit: ['A whole number from 1,000 to 1,000,000,000'],
    });
  });

  it('needs between 1 and 20 sites', () => {
    expect(draftProblems({ ...valid, sites: ' , ' }).sites).toHaveLength(1);
    expect(draftProblems({ ...valid, sites: '' }).sites).toHaveLength(1);
    const many = Array.from({ length: 21 }, (_, i) => `https://s${i}.example.com`).join(',');
    expect(draftProblems({ ...valid, sites: many }).sites).toEqual(['At most 20 sites']);
  });
});
