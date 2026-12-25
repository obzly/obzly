import { App, Button } from 'antd';
import { type JSX, useEffect, useRef, useState } from 'react';

import { type RumSessionRow, rumApi } from '../../../entity/rum';
import { Card } from '../../../shared/ui/v2';
import { isLongRange } from '../lib/ranges';
import { useRumQuery } from '../lib/useRumQuery';
import { QueryBody } from './parts';
import { type SectionProps, loadKey } from './section';
import { SessionsTable } from './tables';

const PAGE_SIZE = 50;

export const SessionsSection = (props: SectionProps): JSX.Element => {
  const { projectId, query, onRefresh, onOpen } = props;
  const { message } = App.useApp();
  const key = loadKey(props);
  const first = useRumQuery(
    (signal) => rumApi.sessions(projectId, query, { limit: PAGE_SIZE }, signal),
    key,
  );
  // Pages after the first, for the answer they continue.
  const [more, setMore] = useState<{ rows: RumSessionRow[]; cursor: string | null } | null>(null);
  const [isLoadingMore, setIsLoadingMore] = useState(false);
  const moreRequest = useRef<AbortController | null>(null);

  useEffect(() => {
    setMore(null);
    setIsLoadingMore(false);
    return () => moreRequest.current?.abort();
  }, [first.data, key]);

  const loadMore = async (cursor: string) => {
    const controller = new AbortController();
    moreRequest.current = controller;
    setIsLoadingMore(true);
    try {
      const next = await rumApi.sessions(
        projectId,
        query,
        { cursor, limit: PAGE_SIZE },
        controller.signal,
      );
      if (controller.signal.aborted) return;
      setMore((previous) => ({
        rows: [...(previous?.rows ?? []), ...(next.sessions ?? [])],
        cursor: next.nextCursor,
      }));
    } catch (e) {
      if (controller.signal.aborted) return;
      message.error((e as Error).message);
    }
    setIsLoadingMore(false);
  };

  return (
    <QueryBody query={first} onRetry={onRefresh}>
      {(data) => {
        const known = new Set<string>();
        // A session still going can come back on a later page.
        const rows = [...(data.sessions ?? []), ...(more?.rows ?? [])].filter((row) => {
          if (known.has(row.id)) return false;
          known.add(row.id);
          return true;
        });
        const cursor = more ? more.cursor : data.nextCursor;
        return (
          <Card
            title="Sessions"
            subtitle={
              <>
                {isLongRange(query.range) && 'Showing the latest 24 hours. '}A session is one
                browser tab until 30 minutes without activity. No names, emails or IP addresses are
                kept.
              </>
            }
          >
            <SessionsTable rows={rows} onOpen={(id) => onOpen({ kind: 'session', id })} />
            {cursor && (
              <div className="mt-3 flex justify-center">
                <Button loading={isLoadingMore} onClick={() => void loadMore(cursor)}>
                  Show more
                </Button>
              </div>
            )}
          </Card>
        );
      }}
    </QueryBody>
  );
};
