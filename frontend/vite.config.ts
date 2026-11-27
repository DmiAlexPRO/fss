import react from '@vitejs/plugin-react'
import { defineConfig } from 'vite'

export default defineConfig({
  plugins: [
    react(),
    {
      name: 'fss-antd-csp',
      enforce: 'pre',
      transform(source, id) {
        if (!/\/rc-util\/(es|lib)\/Dom\/dynamicCSS\.js$/.test(id)) return
        const assignment = 'var csp = option.csp,'
        if (!source.includes(assignment))
          this.error('Review rc-util nonce support after updating Ant Design.')
        return source.replace(
          assignment,
          `var nonce = document.querySelector('meta[name="csp-nonce"]')?.content;
           var csp = option.csp ?? (nonce && nonce !== '__CSP_NONCE__' ? { nonce } : undefined),`,
        )
      },
    },
  ],
  build: {
    target: ['chrome120', 'edge120'],
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (/[/\\]node_modules[/\\](react|react-dom|scheduler)[/\\]/.test(id)) return 'react'
        },
      },
    },
  },
})
