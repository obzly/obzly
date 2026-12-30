import { describe, expect, it, vi } from 'vitest';

import { UserRole } from '../../users/model/UserRole';

vi.mock('../../../constants', () => ({ getApiBase: () => '/api/v1' }));
vi.mock('../../../shared/api/apiHelper', () => ({ apiHelper: { fetchGetJson: vi.fn() } }));

const { apiHelper } = await import('../../../shared/api/apiHelper');
const { diskApi } = await import('./diskApi');

describe('getDiskUsage', () => {
  it('asks the Site only for its administrators', async () => {
    const get = vi.mocked(apiHelper.fetchGetJson).mockResolvedValue({ usedSpaceBytes: 1 });

    expect(await diskApi.getDiskUsage(UserRole.MEMBER)).toBeUndefined();
    expect(await diskApi.getDiskUsage(undefined)).toBeUndefined();
    expect(get).not.toHaveBeenCalled();

    expect(await diskApi.getDiskUsage(UserRole.ADMIN)).toEqual({ usedSpaceBytes: 1 });
  });
});
