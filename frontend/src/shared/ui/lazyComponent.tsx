import type { ComponentProps, ComponentType, JSX, ReactNode } from 'react';

import { lazyNamed } from '../lib/lazyWithReload';
import { LazyBoundary } from './LazyBoundary';

/**
 * A named export loaded on first render, behind its own Suspense and error
 * boundary, so call sites stay plain JSX. Pages that take `contentHeight` get a
 * spinner of that height; pass `fallback: null` for modals and drawers.
 */
export const lazyComponent = <
  // eslint-disable-next-line @typescript-eslint/no-explicit-any -- same bound as React.lazy
  M extends Record<K, ComponentType<any>>,
  K extends keyof M,
>(
  load: () => Promise<M>,
  name: K,
  options: { fallback?: ReactNode } = {},
): ((props: ComponentProps<M[K]>) => JSX.Element) => {
  const Lazy = lazyNamed(load, name) as unknown as ComponentType<ComponentProps<M[K]>>;
  const Loaded = (props: ComponentProps<M[K]>): JSX.Element => {
    const height = (props as { contentHeight?: unknown }).contentHeight;
    return (
      <LazyBoundary
        fallback={options.fallback}
        height={typeof height === 'number' ? height : undefined}
      >
        <Lazy {...props} />
      </LazyBoundary>
    );
  };
  Loaded.displayName = `Lazy(${String(name)})`;
  return Loaded;
};
