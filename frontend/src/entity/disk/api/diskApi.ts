import { getApiBase } from '../../../constants';
import RequestOptions from '../../../shared/api/RequestOptions';
import { apiHelper } from '../../../shared/api/apiHelper';
import { UserRole } from '../../users/model/UserRole';
import type { DiskUsage } from '../model/DiskUsage';

export const diskApi = {
  /** Undefined for users who aren't administrators of the Site: it refuses them, so don't ask. */
  async getDiskUsage(role: UserRole | undefined): Promise<DiskUsage | undefined> {
    if (role !== UserRole.ADMIN) return undefined;
    const requestOptions: RequestOptions = new RequestOptions();
    try {
      return await apiHelper.fetchGetJson<DiskUsage>(
        `${getApiBase()}/disk/usage`,
        requestOptions,
        true,
      );
    } catch (e) {
      if ((e as { status?: number }).status === 403) {
        return undefined;
      }
      throw e;
    }
  },
};
