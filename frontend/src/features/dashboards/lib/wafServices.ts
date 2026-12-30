import { queryApi } from '../../../entity/query';
import { DEFAULT_WAF_SERVICE, HAS_WAF_RECORD, type WafService } from './awsWafTemplate';

const HOUR_MS = 3_600_000;
const MAX_SERVICES = 100;

export interface FoundWafServices {
  services: string[];
  /** Stopped at the newest WAF logs: other services may have older ones. */
  isPartial: boolean;
}

/**
 * The services whose recent logs carry a WAF record. Reads the last hour; only when that has
 * none, the last day from its newest end, up to the first logs found.
 */
export async function findWafServices(
  projectId: string,
  signal: AbortSignal,
): Promise<FoundWafServices> {
  const now = Date.now();
  const servicesOf = async (hours: number, sampleRows?: number) => {
    const { values, sampledFrom } = await queryApi.getFieldValues(
      projectId,
      {
        field: 'service_name',
        query: { type: 'condition', condition: HAS_WAF_RECORD },
        timeRange: {
          from: new Date(now - hours * HOUR_MS).toISOString(),
          to: new Date(now).toISOString(),
        },
        limit: MAX_SERVICES,
        sampleRows,
      },
      signal,
    );
    return { services: values.map((v) => v.value).sort(), isPartial: !!sampledFrom };
  };
  const lastHour = await servicesOf(1);
  return lastHour.services.length > 0 ? lastHour : servicesOf(24, 1);
}

/** The name the dialog starts with; '' when several were found and none is the usual one. */
export function suggestedWafService(found: string[]): string {
  if (found.length === 0 || found.includes(DEFAULT_WAF_SERVICE)) return DEFAULT_WAF_SERVICE;
  return found.length === 1 ? found[0] : '';
}

export const wafDashboardTitle = (service: WafService): string =>
  !service || service === DEFAULT_WAF_SERVICE ? 'AWS WAF' : `AWS WAF - ${service}`.slice(0, 255);

/** Why a typed name can't be used, or null. */
export function wafServiceProblem(service: string): string | null {
  if (!service.trim()) return 'Choose or type a service name';
  // A dashboard variable, which would switch Keep fast off and find nothing.
  if (service.includes('${')) return 'A service name can’t contain ${';
  return service.length > 255 ? 'At most 255 characters' : null;
}
