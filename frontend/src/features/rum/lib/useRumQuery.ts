import { useEffect, useState } from 'react';

interface QueryState<T> {
  data: T | null;
  error: Error | null;
  isLoading: boolean;
}

/**
 * Loads whenever key changes and cancels the load it replaces. The previous answer stays
 * while the next one loads (pages dim it) and goes when that load fails.
 */
export const useRumQuery = <T>(
  load: (signal: AbortSignal) => Promise<T>,
  key: string,
): QueryState<T> => {
  const [state, setState] = useState<QueryState<T>>({ data: null, error: null, isLoading: true });

  useEffect(() => {
    const controller = new AbortController();
    setState((previous) => ({ ...previous, isLoading: true }));
    load(controller.signal)
      .then((data) => {
        if (!controller.signal.aborted) setState({ data, error: null, isLoading: false });
      })
      .catch((e: unknown) => {
        if (controller.signal.aborted) return;
        const error = e instanceof Error ? e : new Error('Something went wrong');
        setState({ data: null, error, isLoading: false });
      });
    return () => controller.abort();
  }, [key]);

  return state;
};
