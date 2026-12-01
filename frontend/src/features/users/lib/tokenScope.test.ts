import { describe, expect, it } from 'vitest';

import { pickedToolsets, projectSummary, siteSummary, toolsetSummary } from './tokenScope';

const toolsets = [
  { name: 'core', title: 'Core', description: '' },
  { name: 'cost', title: 'Cloud cost', description: '' },
  { name: 'posture', title: 'Cloud posture', description: '' },
  { name: 'write', title: 'Changes', description: '' },
];

describe('toolsetSummary', () => {
  it('names a token from before toolsets as having every tool', () => {
    expect(toolsetSummary({ sites: [], projects: [], toolsets: ['all'] }, toolsets)).toBe(
      'All tools',
    );
  });

  it('lists core and the picked toolsets by title', () => {
    expect(toolsetSummary({ sites: [], projects: [], toolsets: ['core', 'cost'] }, toolsets)).toBe(
      'Core, Cloud cost',
    );
  });
});

describe('pickedToolsets', () => {
  it('expands all and leaves out core and write', () => {
    expect(pickedToolsets({ sites: [], projects: [], toolsets: ['all'] }, toolsets)).toEqual([
      'cost',
      'posture',
    ]);
  });
});

describe('site and project summaries', () => {
  it('say all when nothing is chosen', () => {
    const scope = { sites: [], projects: [], toolsets: [] };
    expect(siteSummary(scope, [])).toBe('All sites');
    expect(projectSummary(scope, [])).toBe('All projects');
  });

  it('use names, and a short id for a project no longer listed', () => {
    const scope = {
      sites: ['eu-1'],
      projects: ['11111111-1111-1111-1111-111111111111', '22222222-2222-2222-2222-222222222222'],
      toolsets: [],
    };
    expect(siteSummary(scope, [{ id: 'eu-1', label: 'Europe' }])).toBe('Europe');
    expect(
      projectSummary(scope, [
        { id: '11111111-1111-1111-1111-111111111111', name: 'Checkout', siteId: 'eu-1' },
      ]),
    ).toBe('Checkout, 22222222…');
  });
});
