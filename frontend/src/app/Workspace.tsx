import { LogoutOutlined, SafetyCertificateOutlined, TeamOutlined } from '@ant-design/icons'
import { QueryClientProvider } from '@tanstack/react-query'
import { Button, Spin } from 'antd'
import { lazy, Suspense, useEffect, useRef, useState } from 'react'
import { ApiError } from '../api/client'
import type { Scope, SessionController } from '../features/auth/session'
import { failure, Notice, type Feedback } from '../shared/ui/feedback'

function ChunkUnavailable() {
  return (
    <section className="screen-state">
      <Notice
        feedback={{
          type: 'error',
          message: 'Не удалось загрузить раздел. Обновите страницу, чтобы повторить попытку.',
        }}
      />
      <Button type="primary" onClick={() => window.location.reload()}>
        Обновить страницу
      </Button>
    </section>
  )
}

const chunkFallback = () => ({ default: ChunkUnavailable })
const FileWorkspace = lazy(() =>
  import('../features/files/FileWorkspace').then(
    ({ FileWorkspace }) => ({ default: FileWorkspace }),
    chunkFallback,
  ),
)
const SessionDialog = lazy(() =>
  import('../features/sessions/SessionDialog').then(
    ({ SessionDialog }) => ({ default: SessionDialog }),
    chunkFallback,
  ),
)

export function Workspace({
  scope,
  controller,
  active,
}: {
  scope: Scope
  controller: SessionController
  active: boolean
}) {
  const heading = useRef<HTMLElement>(null)
  const sessionsTrigger = useRef<HTMLButtonElement>(null)
  const [sessionsStatus, setSessionsStatus] = useState<'new' | 'closed' | 'open'>('new')
  const [logoutBusy, setLogoutBusy] = useState(false)
  const [feedback, setFeedback] = useState<Feedback>()
  const logoutPending = useRef(false)

  useEffect(() => {
    heading.current?.focus({ preventScroll: true })
  }, [])

  async function signOut() {
    if (!active || logoutPending.current) return
    logoutPending.current = true
    setLogoutBusy(true)
    setFeedback(undefined)
    try {
      await controller.signOut(scope)
    } catch (error) {
      if (controller.current(scope) && !(error instanceof ApiError && error.code === 'unknown')) {
        setFeedback(failure(error))
      }
    } finally {
      logoutPending.current = false
      if (controller.current(scope)) setLogoutBusy(false)
    }
  }

  return (
    <div hidden={!active}>
      <div className="workspace-user">
        <span className="login-chip" dir="auto">
          {scope.session.login}
        </span>
        <Button
          ref={sessionsTrigger}
          type="text"
          icon={<TeamOutlined aria-hidden="true" />}
          onClick={() => setSessionsStatus('open')}
        >
          Сессии
        </Button>
        <Button
          type="text"
          icon={<LogoutOutlined aria-hidden="true" />}
          loading={logoutBusy}
          onClick={() => void signOut()}
        >
          Выйти
        </Button>
      </div>
      <main
        className="workspace-frame"
        ref={heading}
        tabIndex={-1}
        aria-labelledby="workspace-heading"
      >
        <div className="workspace-heading">
          <h1 id="workspace-heading">Ваши файлы</h1>
          <p className="policy-indicator">
            <SafetyCertificateOutlined aria-hidden="true" />
            Антивирусная проверка отключена
          </p>
        </div>
        <Notice feedback={feedback} />
        <QueryClientProvider client={scope.queryClient}>
          <Suspense
            fallback={
              <div role="status">
                <Spin /> Загружаем рабочую область…
              </div>
            }
          >
            <FileWorkspace scope={scope} controller={controller} active={active && !logoutBusy} />
          </Suspense>
        </QueryClientProvider>
        <Suspense fallback={null}>
          {sessionsStatus !== 'new' && (
            <SessionDialog
              scope={scope}
              controller={controller}
              open={sessionsStatus === 'open'}
              active={active}
              close={() => setSessionsStatus('closed')}
              restoreFocus={() => sessionsTrigger.current?.focus({ preventScroll: true })}
            />
          )}
        </Suspense>
      </main>
    </div>
  )
}
