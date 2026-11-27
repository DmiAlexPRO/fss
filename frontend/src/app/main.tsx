import { ConfigProvider } from 'antd'
import ruRU from 'antd/locale/ru_RU'
import { createRoot } from 'react-dom/client'
import { browserSupportsSessions, SessionController } from '../features/auth/session'
import { Brand } from '../shared/ui/Brand'
import { App } from './App'
import './styles.css'

const theme = {
  token: {
    colorPrimary: '#1557c8',
    colorError: '#b62434',
    colorText: '#18293d',
    colorTextSecondary: '#46607a',
    colorBorder: '#cdd8e5',
    borderRadius: 8,
    fontFamily: 'system-ui, "Segoe UI", sans-serif',
    controlHeight: 38,
  },
}

function createController() {
  try {
    return browserSupportsSessions() ? new SessionController() : undefined
  } catch {
    return undefined
  }
}

function UnsupportedBrowser() {
  return (
    <main className="auth-layout">
      <section className="screen-state">
        <h1>Требуется поддерживаемый браузер</h1>
        <p>Откройте страницу по HTTPS в актуальной версии Chrome или Edge.</p>
      </section>
    </main>
  )
}

const nonce = document.querySelector<HTMLMetaElement>('meta[name="csp-nonce"]')?.content
const root = document.getElementById('root')
if (!root) throw new Error('Missing application root')
const controller = createController()

createRoot(root).render(
  <ConfigProvider
    locale={ruRU}
    csp={nonce && nonce !== '__CSP_NONCE__' ? { nonce } : undefined}
    theme={theme}
  >
    <header className="topbar">
      <div className="topbar-inner">
        <Brand />
      </div>
    </header>
    {controller ? <App controller={controller} /> : <UnsupportedBrowser />}
  </ConfigProvider>,
)
