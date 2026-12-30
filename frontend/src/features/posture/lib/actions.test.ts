import { describe, expect, it } from 'vitest';

import type { PostureAction } from '../../../entity/posture';
import { findingCount } from './actions';

describe('an action’s findings', () => {
  it('counts all of them, not only the listed ones, and what an older Site lists', () => {
    const findings = Array.from({ length: 200 }, (_, i) => ({ id: String(i) }));
    const action = { findings, findingCount: 450 } as unknown as PostureAction;
    expect(findingCount(action)).toBe(450);
    expect(findingCount({ ...action, findingCount: undefined })).toBe(200);
  });
});
