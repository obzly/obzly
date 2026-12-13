import { Alert, Input, Select, Switch } from 'antd';

import type { BrowserOptions, Definition, Viewport, WaitFor } from '../../../entity/synthetics';
import { Field } from './editorParts';

const VIEWPORTS: { value: Viewport; label: string }[] = [
  { value: 'desktop', label: 'Desktop (1366 × 768)' },
  { value: 'mobile', label: 'Mobile (390 × 844)' },
];
const WAITS: { value: WaitFor; label: string }[] = [
  { value: 'load', label: 'Page load' },
  { value: 'network_idle', label: 'Network idle' },
  { value: 'selector', label: 'Element (CSS selector)' },
];

/** How a browser monitor opens its page: viewport, when it counts as loaded, failure screenshot. */
export const BrowserFields = ({
  definition,
  onChange,
}: {
  definition: Definition;
  onChange: (change: Partial<Definition>) => void;
}) => {
  const options = definition.browser ?? {};
  const update = (change: Partial<BrowserOptions>) =>
    onChange({ browser: { ...options, ...change } });
  return (
    <>
      <div className="grid gap-3 sm:grid-cols-2">
        <Field label="Viewport">
          <Select
            aria-label="Viewport"
            value={options.viewport ?? 'desktop'}
            options={VIEWPORTS}
            onChange={(viewport) => update({ viewport })}
          />
        </Field>
        <Field label="Wait for">
          <Select
            aria-label="Wait for"
            value={options.waitFor ?? 'load'}
            options={WAITS}
            onChange={(waitFor) => update({ waitFor })}
          />
        </Field>
      </div>
      {options.waitFor === 'selector' && (
        <Field label="Element to wait for" hint="The run fails when it doesn't appear in time.">
          <Input
            className="font-mono"
            aria-label="Element to wait for"
            placeholder="#checkout"
            value={options.selector ?? ''}
            onChange={(event) => update({ selector: event.target.value })}
          />
        </Field>
      )}
      <Field
        label="Failure screenshot"
        hint="Keeps a picture of the page when a run fails, readable by the destination project's members. Turn it off for pages that show personal data."
      >
        <label className="flex items-center gap-2 text-sm">
          <Switch
            size="small"
            checked={options.screenshot !== false}
            onChange={(screenshot) => update({ screenshot })}
          />{' '}
          Take a screenshot when a run fails
        </label>
      </Field>
    </>
  );
};

/** Says where a browser monitor can't run, because no live probe there has a browser. */
export const NoBrowserAlert = ({
  locations,
  everywhere,
  className,
}: {
  locations: string[];
  /** The monitor runs at every location, and none has a browser. */
  everywhere: boolean;
  className?: string;
}) =>
  locations.length === 0 ? null : (
    <Alert
      type="warning"
      showIcon
      className={className}
      title={
        everywhere
          ? 'No location has a probe with a browser, so this monitor does not run'
          : `No probe with a browser at ${locations.join(', ')}, so this monitor does not run there`
      }
      description="Add a browser to a probe at that location: Probe groups shows which ones have a working one."
    />
  );
