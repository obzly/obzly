import { Image, Spin } from 'antd';
import { useEffect, useState } from 'react';

import {
  type BrowserResult,
  type DestinationRef,
  type FailedRequest,
  syntheticsApi,
} from '../../../entity/synthetics';
import { getHttpStatus } from '../../../shared/api/apiHelper';
import { VITALS, type VitalRating, formatVital, rateVital, vitalsOf } from '../lib/browser';
import { STATUS_COLOR } from '../lib/status';

const RATING_COLOR: Record<VitalRating, string> = {
  good: STATUS_COLOR.up,
  'needs improvement': STATUS_COLOR.warn,
  poor: STATUS_COLOR.down,
};

/** The vitals a browser run or range reports, each with its rating in words as well as colour. */
export const VitalTiles = ({ values }: { values: ReturnType<typeof vitalsOf> }) => (
  <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">
    {VITALS.map((vital) => {
      const value = values[vital.key];
      const rating = value === undefined ? undefined : rateVital(vital.key, value);
      return (
        <div
          key={vital.key}
          className="rounded-xl border border-gray-200 px-3 py-2 dark:border-gray-700"
          title={vital.name}
        >
          <div className="text-xs text-gray-500 dark:text-gray-400">{vital.label}</div>
          <div className="text-base font-semibold tabular-nums">
            {formatVital(vital.key, value)}
          </div>
          <div
            className="text-[11px] text-gray-500 dark:text-gray-400"
            style={rating ? { color: RATING_COLOR[rating] } : undefined}
          >
            {rating ?? 'not reported'}
          </div>
        </div>
      );
    })}
  </div>
);

/** A failed run's picture: in the result itself for a test, else read from the destination's Site. */
export const Screenshot = ({
  page,
  destination,
}: {
  page: BrowserResult;
  destination?: DestinationRef;
}) => {
  const [url, setUrl] = useState<string>();
  const [problem, setProblem] = useState<string>();
  const stored = page.screenshot ? undefined : page.screenshotId;
  const siteId = destination?.siteId;
  const projectId = destination?.projectId;

  useEffect(() => {
    setUrl(undefined);
    setProblem(undefined);
    if (!stored || !siteId || !projectId) return;
    const controller = new AbortController();
    let objectUrl: string | undefined;
    syntheticsApi
      .screenshot(siteId, projectId, stored, controller.signal)
      .then((blob) => {
        if (controller.signal.aborted) return;
        objectUrl = URL.createObjectURL(blob);
        setUrl(objectUrl);
      })
      .catch((reason: Error) => {
        if (controller.signal.aborted) return;
        setProblem(getHttpStatus(reason) === 404 ? 'No longer kept on the Site.' : reason.message);
      });
    return () => {
      controller.abort();
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
  }, [stored, siteId, projectId]);

  const source = page.screenshot ? `data:image/jpeg;base64,${page.screenshot}` : url;
  if (source) {
    return (
      <Image
        src={source}
        alt="The page when the run failed"
        className="rounded-xl border border-gray-200 dark:border-gray-700"
        style={{ maxHeight: 320, width: 'auto', maxWidth: '100%' }}
      />
    );
  }
  if (stored && !problem) return <Spin size="small" />;
  return (
    <span className="text-xs text-gray-500 dark:text-gray-400">
      {problem ?? `No screenshot: ${page.screenshotNote}`}
    </span>
  );
};

/** "3 page errors (first 2 shown)". */
const listTitle = (label: string, count: number, shown: number) =>
  `${label} (${count}${shown < count ? `, first ${shown} shown` : ''})`;

const requestProblem = (request: FailedRequest) =>
  request.blocked
    ? "blocked by the probe's address rules"
    : request.status
      ? `HTTP ${request.status}`
      : (request.error ?? 'failed');

/** What a browser run saw on the page: vitals, screenshot, errors and failed requests. */
export const BrowserRunDetail = ({
  page,
  destination,
  Section,
}: {
  page: BrowserResult;
  destination?: DestinationRef;
  Section: React.ComponentType<{ title: string; children: React.ReactNode }>;
}) => {
  const requests = page.failedRequests ?? [];
  const errorList = (messages: string[]) => (
    <ul className="m-0 flex max-h-48 list-none flex-col gap-1 overflow-auto rounded-xl bg-gray-50 p-3 font-mono text-xs dark:bg-gray-900">
      {messages.map((message, index) => (
        <li key={index} className="break-words whitespace-pre-wrap">
          {message}
        </li>
      ))}
    </ul>
  );
  return (
    <>
      <Section title="Web Vitals">
        <VitalTiles values={vitalsOf(page)} />
      </Section>
      {(page.screenshot || page.screenshotId || page.screenshotNote) && (
        <Section title="Screenshot">
          <Screenshot page={page} destination={destination} />
        </Section>
      )}
      {page.pageErrors?.length ? (
        <Section
          title={listTitle(
            'Uncaught page errors',
            page.pageErrorCount ?? page.pageErrors.length,
            page.pageErrors.length,
          )}
        >
          {errorList(page.pageErrors)}
        </Section>
      ) : null}
      {page.consoleErrors?.length ? (
        <Section
          title={listTitle(
            'Console errors',
            page.consoleErrorCount ?? page.consoleErrors.length,
            page.consoleErrors.length,
          )}
        >
          {errorList(page.consoleErrors)}
        </Section>
      ) : null}
      {requests.length ? (
        <Section
          title={listTitle(
            'Failed requests',
            page.failedRequestCount ?? requests.length,
            requests.length,
          )}
        >
          <ul className="m-0 flex max-h-48 list-none flex-col gap-1 overflow-auto p-0 text-xs">
            {requests.map((request, index) => (
              <li key={index} className="break-all">
                <span className="font-mono">{request.url}</span>
                <span className="text-gray-500 dark:text-gray-400">
                  {request.type ? ` · ${request.type.toLowerCase()}` : ''} ·{' '}
                  {requestProblem(request)}
                </span>
              </li>
            ))}
          </ul>
        </Section>
      ) : null}
    </>
  );
};
