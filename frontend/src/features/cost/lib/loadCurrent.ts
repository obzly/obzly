interface Handlers<T> {
  loaded: (value: T) => void;
  failed: (reason: Error) => void;
}

/**
 * Loads what belongs to the selected Site or project. Returns the effect's cleanup: once another
 * one is selected, a late answer is dropped instead of shown, and saved, under the new one.
 */
export const loadCurrent = <T>(load: () => Promise<T>, { loaded, failed }: Handlers<T>) => {
  let current = true;
  load().then(
    (value) => {
      if (current) loaded(value);
    },
    (reason: Error) => {
      if (current) failed(reason);
    },
  );
  return () => {
    current = false;
  };
};
