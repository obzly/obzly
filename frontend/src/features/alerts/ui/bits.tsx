import type { HTMLAttributes, JSX, ReactNode } from 'react';

export type PillTone = 'bad' | 'warn' | 'ok' | 'info' | 'purple' | 'muted';

const TONE: Record<PillTone, string> = {
  bad: 'bg-red-500/15 text-[var(--v2-red)]',
  warn: 'bg-amber-500/15 text-[var(--v2-orange)]',
  // Green in every theme: OK is a status, not the brand accent.
  ok: 'bg-emerald-600/10 text-emerald-600 dark:bg-emerald-500/15 dark:text-emerald-500',
  info: 'bg-blue-500/15 text-[var(--v2-blue)]',
  purple: 'bg-violet-500/15 text-[var(--v2-purple)]',
  muted: 'bg-[var(--v2-panel2)] text-gray-700 dark:text-gray-200',
};

/** Rounded status pill; props are spread so antd Tooltip can wrap it. */
export const Pill = ({
  tone,
  children,
  className = '',
  ...rest
}: HTMLAttributes<HTMLSpanElement> & { tone: PillTone; children: ReactNode }): JSX.Element => (
  <span
    {...rest}
    className={`inline-flex items-center gap-1.5 rounded-full px-2.5 py-0.5 text-xs font-medium whitespace-nowrap ${TONE[tone]} ${className}`}
  >
    {children}
  </span>
);

/** Small bordered chip for label pairs and channel names. */
export const Chip = ({
  children,
  mono,
  danger,
}: {
  children: ReactNode;
  mono?: boolean;
  danger?: boolean;
}): JSX.Element => (
  <span
    className={`inline-flex items-center rounded-md border bg-[var(--v2-panel2)] px-1.5 py-px text-[11.5px] ${
      mono ? 'font-mono' : ''
    } ${
      danger
        ? 'border-dashed border-red-400 text-[var(--v2-red)]'
        : 'border-[var(--v2-border)] text-gray-800 dark:text-gray-100'
    }`}
  >
    {children}
  </span>
);

/** Label above a form control, with optional help underneath. */
export const Field = ({
  label,
  help,
  children,
  className = '',
}: {
  label: string;
  help?: string;
  children: ReactNode;
  className?: string;
}): JSX.Element => (
  <div className={`flex min-w-0 flex-col gap-1 ${className}`}>
    <span className="text-[13px] font-medium text-gray-700 dark:text-gray-200">{label}</span>
    {children}
    {help && <span className="text-xs text-gray-500 dark:text-gray-400">{help}</span>}
  </div>
);
