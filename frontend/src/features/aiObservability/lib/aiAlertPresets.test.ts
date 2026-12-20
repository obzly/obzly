import { describe, expect, it } from 'vitest';

import { AI_ALERT_PRESETS } from './aiAlertPresets';

describe('AI alert presets', () => {
  it('are complete metric rules with unique keys', () => {
    const keys = new Set(AI_ALERT_PRESETS.map((preset) => preset.key));
    expect(keys.size).toBe(AI_ALERT_PRESETS.length);
    for (const { draft } of AI_ALERT_PRESETS) {
      expect(draft.source).toBe('metrics');
      expect(draft.query?.promql).toBeTruthy();
      expect(draft.query?.promql).not.toMatch(/\$\{|gen_ai\.\w/);
      expect(draft.name).toBeTruthy();
      expect(draft.summary).not.toContain('{{');
      expect(typeof draft.threshold).toBe('number');
    }
  });

  it('compares the token spike with the same hour a day before', () => {
    const spike = AI_ALERT_PRESETS.find((preset) => preset.key === 'llm-token-spike')!;
    expect(spike.draft.query?.promql).toContain('offset 1d');
  });
});
