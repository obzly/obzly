import { getApiBase } from '../../../constants';
import RequestOptions from '../../../shared/api/RequestOptions';
import { apiHelper } from '../../../shared/api/apiHelper';
import type { DiskUsage } from '../model/DiskUsage';

export const diskApi = {
  /** Undefined for users who aren't administrators: the Site refuses them. */
  async getDiskUsage(): Promise<DiskUsage | undefined> {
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
