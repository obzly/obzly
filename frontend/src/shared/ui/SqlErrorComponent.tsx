import type { JSX } from 'react';

interface Props {
  message: string;
}

/** A SQL error; its excerpt of the statement keeps its lines, so the ^ stays under the mistake. */
export const SqlErrorComponent = ({ message }: Props): JSX.Element => {
  const start = message.indexOf('\n\nLINE ');
  if (start < 0) return <>{message}</>;
  return (
    <div className="inline-block max-w-full text-left align-top">
      {message.slice(0, start)}
      <pre className="m-0 mt-1 overflow-x-auto font-mono text-xs">{message.slice(start + 2)}</pre>
    </div>
  );
};
