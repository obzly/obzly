import { afterEach, describe, expect, it, vi } from 'vitest';

import { queryApi } from '../../../entity/query';
import {
  findWafServices,
  suggestedWafService,
  wafDashboardTitle,
  wafServiceProblem,
} from './wafServices';

const signal = new AbortController().signal;

const answer = (...services: string[]) => ({
  values: services.map((value) => ({ value, count: 1 })),
  matchedRows: services.length,
});

const hoursOf = (range?: { from?: string; to: string }) =>
  (Date.parse(range!.to) - Date.parse(range!.from!)) / 3_600_000;

// The real module needs a browser's window.
vi.mock('../../../entity/query', () => ({ queryApi: { getFieldValues: vi.fn() } }));

afterEach(() => vi.mocked(queryApi.getFieldValues).mockReset());

describe('findWafServices', () => {
  it('reads the last hour only, when it has WAF logs', async () => {
    const ask = vi.mocked(queryApi.getFieldValues).mockResolvedValue(answer('b', 'a'));
    expect(await findWafServices('p1', signal)).toEqual({ services: ['a', 'b'], isPartial: false });
    expect(ask).toHaveBeenCalledTimes(1);
    const [, request] = ask.mock.calls[0];
    expect(request.field).toBe('service_name');
    expect(request.query?.condition).toEqual({
      field: 'webaclId',
      operator: 'exists',
      value: null,
    });
    expect(hoursOf(request.timeRange)).toBe(1);
  });

  it('then looks through the last day up to the first WAF logs', async () => {
    const ask = vi
      .spyOn(queryApi, 'getFieldValues')
      .mockResolvedValueOnce(answer())
      .mockResolvedValueOnce(answer('aws-waf'));
    expect(await findWafServices('p1', signal)).toEqual({
      services: ['aws-waf'],
      isPartial: false,
    });
    const [, request] = ask.mock.calls[1];
    expect(hoursOf(request.timeRange)).toBe(24);
    expect(request.sampleRows).toBe(1);
  });

  it('says when it stopped before the whole day was read', async () => {
    vi.mocked(queryApi.getFieldValues)
      .mockResolvedValueOnce(answer())
      .mockResolvedValueOnce({ ...answer('aws-waf-eu'), sampledFrom: '2026-12-30T01:00:00Z' });
    expect(await findWafServices('p1', signal)).toEqual({
      services: ['aws-waf-eu'],
      isPartial: true,
    });
  });
});

describe('the dialog’s defaults', () => {
  it('starts with aws-waf, else the only service found', () => {
    expect(suggestedWafService([])).toBe('aws-waf');
    expect(suggestedWafService(['aws-waf-eu', 'aws-waf'])).toBe('aws-waf');
    expect(suggestedWafService(['aws-waf-eu'])).toBe('aws-waf-eu');
    expect(suggestedWafService(['aws-waf-eu', 'aws-waf-us'])).toBe('');
  });

  it('names the dashboard after the service', () => {
    expect(wafDashboardTitle('aws-waf')).toBe('AWS WAF');
    expect(wafDashboardTitle(null)).toBe('AWS WAF');
    expect(wafDashboardTitle('aws-waf-eu')).toBe('AWS WAF - aws-waf-eu');
  });

  it('refuses an empty name and a variable', () => {
    expect(wafServiceProblem(' ')).not.toBeNull();
    expect(wafServiceProblem('a-${webacl}')).not.toBeNull();
    expect(wafServiceProblem("o'hara")).toBeNull();
  });
});
