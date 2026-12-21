import tailwindcss from '@tailwindcss/vite';
import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

// Big libraries get their own chunks: they change less often than the app, so
// browsers keep them cached across upgrades, and pages that don't chart or
// edit queries never download ECharts or CodeMirror.
const vendorChunk = (name: string, packages: string[], priority: number) => ({
  name,
  test: new RegExp(`[\\\\/]node_modules[\\\\/](${packages.join('|')})[\\\\/]`),
  priority,
});

// https://vite.dev/config/
export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: {
    // The ECharts chunk alone is about 650 kB; it loads only with chart pages.
    chunkSizeWarningLimit: 700,
    rolldownOptions: {
      output: {
        codeSplitting: {
          groups: [
            // @babel/runtime too: the sign-in page needs it, and the Prism group would otherwise take it.
            vendorChunk(
              'react',
              ['react', 'react-dom', 'react-router', 'scheduler', '@babel[\\\\/]runtime'],
              40,
            ),
            vendorChunk('echarts', ['echarts', 'zrender'], 30),
            vendorChunk(
              'codemirror',
              ['@codemirror', '@lezer', '@marijn', 'crelt', 'style-mod', 'w3c-keyname'],
              30,
            ),
            vendorChunk('prism', ['react-syntax-highlighter', 'refractor', 'prismjs'], 30),
            // Only what the sign-in page needs; the rest of antd splits with the pages using it.
            {
              ...vendorChunk(
                'antd',
                ['antd', '@ant-design', '@rc-component', 'rc-[^\\\\/]+', '@emotion', 'dayjs'],
                20,
              ),
              tags: ['$initial' as const],
            },
          ],
        },
      },
    },
  },
});
