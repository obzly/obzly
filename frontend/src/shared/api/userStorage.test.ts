import { describe, expect, it } from 'vitest';

import { clearUserStorage } from './userStorage';

const fakeStorage = (entries: Record<string, string>) => {
  const map = new Map(Object.entries(entries));
  return {
    get length() {
      return map.size;
    },
    key: (index: number) => [...map.keys()][index] ?? null,
    removeItem: (key: string) => void map.delete(key),
    keys: () => [...map.keys()].sort(),
  };
};

describe('clearUserStorage', () => {
  it("removes the signed-out user's searches and selections, keeps display preferences", () => {
    const storage = fakeStorage({
      obzly_user_id: 'u-1',
      'obzly-saved-searches:p-1': '[]',
      'obzly-recent-queries:p-1': '["customer_id:42"]',
      'obzly-frequent-fields:p-1': '{}',
      'obzly-query-0b6f3c1e-1111-4222-8333-444455556666': '{}',
      obzly_recent_locations: '[]',
      obzly_selected_site_id: 'eu',
      'selected_project_id:site:eu': 'p-1',
      'obzly_ingest_endpoint:site:eu': 'https://ingest.example.com',
      'obzly-theme-prefs': '{}',
      'obzly-display-timezone': 'UTC',
      'obzly-query-results-wrap': 'true',
      'obzly-logs-view': '{}',
    });

    clearUserStorage(storage);

    expect(storage.keys()).toEqual([
      'obzly-display-timezone',
      'obzly-logs-view',
      'obzly-query-results-wrap',
      'obzly-theme-prefs',
    ]);
  });
});
