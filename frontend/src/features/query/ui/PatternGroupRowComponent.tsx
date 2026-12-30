import { DownOutlined, RightOutlined } from '@ant-design/icons';
import React from 'react';

import { useTheme } from '../../../shared/theme';
import { Sparkline } from '../../../shared/ui/v2';
import type { PatternGroup } from '../lib/patternGroups';
import { LevelPillComponent } from './LevelPillComponent';

interface Props {
  group: PatternGroup;
  /** Lines in the range, for the group's share. */
  total: number;
  isOpen: boolean;
  onToggle: () => void;
}

/** The Patterns table's row for patterns that differ in one word; opens to show them. */
export const PatternGroupRowComponent = ({
  group,
  total,
  isOpen,
  onToggle,
}: Props): React.JSX.Element => {
  const { definition } = useTheme();
  const Arrow = isOpen ? DownOutlined : RightOutlined;
  return (
    <tr className="border-t border-gray-100 bg-gray-50/70 dark:border-gray-700/60 dark:bg-gray-900/30">
      <td className="max-w-[360px] py-2 pr-3">
        <button
          type="button"
          aria-expanded={isOpen}
          onClick={onToggle}
          className="flex w-full min-w-0 cursor-pointer items-start gap-1.5 text-left"
        >
          <Arrow className="mt-1 text-[10px] text-gray-500 dark:text-gray-400" />
          <span className="flex min-w-0 flex-col gap-0.5">
            <span
              className="truncate font-mono text-[12.5px] text-gray-900 dark:text-gray-100"
              title={group.template}
            >
              {group.template}
            </span>
            <span className="flex items-center gap-1.5 text-xs text-gray-500 dark:text-gray-400">
              <span className="truncate">
                {group.patterns[0].services.join(', ') || 'no service'}
              </span>
              <LevelPillComponent level={group.patterns[0].level} />
            </span>
          </span>
        </button>
      </td>
      <td className="py-2 pr-3">
        <Sparkline
          values={group.series}
          color={definition.colors.muted}
          height={24}
          label={`${group.template} trend`}
        />
      </td>
      <td className="py-2 pr-3 text-right font-mono">{group.count.toLocaleString()}</td>
      <td className="py-2 pr-3 text-xs text-gray-500 dark:text-gray-400">
        {total > 0 ? `${((group.count / total) * 100).toFixed(1)}%` : 'n/a'}
      </td>
      <td colSpan={2} className="py-2 text-xs text-gray-500 dark:text-gray-400">
        {group.patterns.length} similar patterns, one word differs
      </td>
    </tr>
  );
};
