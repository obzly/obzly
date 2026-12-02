// What a signed-in user searched for or opened. Cleared at sign-out so the next person
// on a shared screen can't read it back; display preferences (theme, views) stay.
const USER_DATA_KEYS = [
  /^obzly_user_id$/,
  /^obzly-saved-searches:/,
  /^obzly-recent-queries:/,
  /^obzly-frequent-fields:/,
  /^obzly-query-(?!results)/,
  /^obzly_recent_locations$/,
  /^obzly_selected_site_id$/,
  /^selected_project_id/,
  /^obzly_ingest_endpoint:/,
];

type KeyedStorage = Pick<Storage, 'length' | 'key' | 'removeItem'>;

export const clearUserStorage = (storage: KeyedStorage | undefined = globalThis.localStorage) => {
  if (!storage) return;
  const keys: string[] = [];
  for (let i = 0; i < storage.length; i++) {
    const key = storage.key(i);
    if (key && USER_DATA_KEYS.some((pattern) => pattern.test(key))) keys.push(key);
  }
  keys.forEach((key) => storage.removeItem(key));
};
