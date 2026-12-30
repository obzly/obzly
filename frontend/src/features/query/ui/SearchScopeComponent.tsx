import { Button } from 'antd';
import React from 'react';

interface Props {
  searchText: string;
  /** What else narrows the view, such as hidden levels. */
  otherFilters: string[];
  onClear: () => void;
}

/** What of the search narrows a Logs view, with a link that clears it; nothing when every log counts. */
export const SearchScopeComponent = ({
  searchText,
  otherFilters,
  onClear,
}: Props): React.JSX.Element | null => {
  const text = searchText.trim();
  if (!text && otherFilters.length === 0) return null;
  return (
    <>
      {text && (
        <>
          {' '}
          · matching the search <code className="font-mono">{text}</code>
        </>
      )}
      {otherFilters.length > 0 && <> · {otherFilters.join(' · ')}</>}{' '}
      <Button type="link" size="small" className="!h-auto !p-0 !text-xs" onClick={onClear}>
        Clear
      </Button>
    </>
  );
};
