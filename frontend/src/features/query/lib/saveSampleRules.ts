import { type LogSampleRule, projectApi } from '../../../entity/projects';

/** Changes the project's log sampling rules, starting from those saved now. */
export const saveSampleRules = async (
  projectId: string,
  change: (rules: LogSampleRule[]) => LogSampleRule[],
): Promise<void> => {
  const policies = await projectApi.getRetentionPolicies(projectId);
  const logs = policies.find((p) => p.signal === 'logs');
  if (!logs) throw new Error('This project has no log retention settings');
  await projectApi.setRetentionPolicies(projectId, [
    { ...logs, sampleRules: change(logs.sampleRules ?? []) },
  ]);
};
