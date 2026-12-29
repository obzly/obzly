import { describe, expect, it } from 'vitest';

import { formatDuration, triggerTypeColor, triggerTypeLabel } from './sessionFormat';

const MINUTE = 60_000;
const HOUR = 60 * MINUTE;

describe('formatDuration', () => {
  it.each([
    [45_000, '45 s'],
    [12 * MINUTE, '12 min'],
    [2 * HOUR + 5 * MINUTE, '2 h 5 min'],
    [24 * HOUR, '24 h'],
    [47 * HOUR, '47 h'],
    [48 * HOUR, '2 d'],
    [76 * HOUR + 10 * MINUTE, '3 d 4 h'],
  ])('%d ms is %s', (ms, text) => expect(formatDuration(ms)).toBe(text));
});

describe('trigger types', () => {
  it('names a failing monitor, in a color of its own', () => {
    expect(triggerTypeLabel('monitor_down')).toBe('Monitor down');
    expect(triggerTypeColor('monitor_down')).not.toBe(triggerTypeColor('error_log'));
  });

  it('shows an unknown type as it came', () => {
    expect(triggerTypeLabel('something_new')).toBe('something_new');
  });
});
