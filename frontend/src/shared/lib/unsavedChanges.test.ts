import { describe, expect, it, vi } from 'vitest';

import { leaveForm, markUnsaved } from './unsavedChanges';

describe('leaving a form', () => {
  it('asks only while something is unsaved, and goes on after a yes', () => {
    const confirm = vi.fn();
    const go = vi.fn();
    const unmark = markUnsaved();

    leaveForm(confirm, go);
    expect(go).not.toHaveBeenCalled();
    confirm.mock.calls[0][0].onOk();
    expect(go).toHaveBeenCalledTimes(1);

    unmark();
    leaveForm(confirm, go);
    expect(confirm).toHaveBeenCalledTimes(1);
    expect(go).toHaveBeenCalledTimes(2);
  });
});
