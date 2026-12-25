import type { JSX } from 'react';

interface TabItem<K extends string> {
  key: K;
  label: string;
}

/** The v2 page tabs: soft accent pill on the selected one. */
export const PillTabs = <K extends string>({
  items,
  active,
  onChange,
  label,
}: {
  items: TabItem<K>[];
  active: K;
  onChange: (key: K) => void;
  label: string;
}): JSX.Element => (
  <div role="tablist" aria-label={label} className="flex flex-wrap gap-1">
    {items.map((item) => {
      const on = item.key === active;
      return (
        <button
          key={item.key}
          type="button"
          role="tab"
          aria-selected={on}
          onClick={() => onChange(item.key)}
          className={`min-h-9 cursor-pointer rounded-[10px] border-0 px-3.5 py-2 text-sm ${
            on
              ? 'bg-[var(--v2-ok-soft)] font-semibold text-[var(--v2-accent)]'
              : 'bg-transparent text-gray-500 hover:text-gray-900 dark:text-gray-400 dark:hover:text-gray-50'
          }`}
        >
          {item.label}
        </button>
      );
    })}
  </div>
);
