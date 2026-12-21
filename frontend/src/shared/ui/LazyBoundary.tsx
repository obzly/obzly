import { LoadingOutlined } from '@ant-design/icons';
import { Button, Spin } from 'antd';
import { Component, type ReactNode, Suspense } from 'react';

interface Props {
  children: ReactNode;
  /** Shown while a lazy part loads; defaults to a centred spinner, `null` shows nothing. */
  fallback?: ReactNode;
  /** Height of the default spinner and error box (the page's content height). */
  height?: number | string;
}

interface State {
  error?: Error;
}

export const PageSpinner = ({ height }: { height?: number | string }): React.JSX.Element => (
  <div className="flex grow items-center justify-center" style={{ height: height ?? '100vh' }}>
    <Spin indicator={<LoadingOutlined spin />} size="large" />
  </div>
);

/** Suspense for lazily loaded pages, with an error state when their code can't be loaded. */
export class LazyBoundary extends Component<Props, State> {
  state: State = {};

  static getDerivedStateFromError(error: Error): State {
    return { error };
  }

  render(): ReactNode {
    const { children, fallback, height } = this.props;
    if (this.state.error) {
      return (
        <div
          className="flex grow items-center justify-center px-5"
          style={{ height: height ?? '100vh' }}
        >
          <div className="flex max-w-md flex-col items-center gap-3 text-center">
            <div className="text-lg font-semibold">This page couldn&apos;t be loaded</div>
            <div className="text-gray-500 dark:text-gray-300">
              Obzly may have been updated, or the connection dropped. Reload to try again.
            </div>
            <Button type="primary" onClick={() => window.location.reload()}>
              Reload
            </Button>
          </div>
        </div>
      );
    }
    return (
      <Suspense fallback={fallback !== undefined ? fallback : <PageSpinner height={height} />}>
        {children}
      </Suspense>
    );
  }
}
