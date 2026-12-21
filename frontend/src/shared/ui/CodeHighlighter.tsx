import { type CSSProperties, type JSX, Suspense, lazy } from 'react';

import { importWithReload } from '../lib/lazyWithReload';

const PrismHighlighter = lazy(() =>
  importWithReload(() => import('./prismHighlighter')).then((module) => ({
    default: module.PrismHighlighter,
  })),
);

interface Props {
  language: string;
  children: string;
  customStyle?: CSSProperties;
  showLineNumbers?: boolean;
}

// Matches the Prism "tomorrow" theme's block so the text doesn't jump when colours arrive.
const plainStyle: CSSProperties = {
  color: '#ccc',
  background: '#2d2d2d',
  fontFamily: "Consolas, Monaco, 'Andale Mono', 'Ubuntu Mono', monospace",
  lineHeight: 1.5,
  whiteSpace: 'pre',
  tabSize: 4,
  padding: '1em',
  margin: '.5em 0',
  overflow: 'auto',
};

/** Syntax-highlighted code; the highlighter loads on first use and shows plain text until then. */
export const CodeHighlighter = ({ children, customStyle, ...rest }: Props): JSX.Element => (
  <Suspense fallback={<pre style={{ ...plainStyle, ...customStyle }}>{children}</pre>}>
    <PrismHighlighter customStyle={customStyle} {...rest}>
      {children}
    </PrismHighlighter>
  </Suspense>
);
