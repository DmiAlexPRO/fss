import { Button, Spin } from 'antd'
import { useEffect, useState, useSyncExternalStore } from 'react'
import { describe } from '../api/client'
import { LoginForm } from '../features/auth/LoginForm'
import type { SessionController } from '../features/auth/session'
import { Notice, type Feedback } from '../shared/ui/feedback'
import { Workspace } from './Workspace'

export function App({ controller }: { controller: SessionController }) {
  const screen = useSyncExternalStore(controller.subscribe, controller.snapshot)
  const [notice, setNotice] = useState<{ feedback: Feedback; generation: number }>()
  const scope = screen.kind === 'guest' ? undefined : screen.scope
  const keepLoginForm =
    screen.kind === 'guest' ||
    ((screen.kind === 'checking' || screen.kind === 'unavailable') && screen.keepLoginForm)

  useEffect(() => {
    const stop = controller.start()
    controller.onUncertain = (error, generation) =>
      setNotice({ feedback: { type: 'warning', message: describe(error) }, generation })
    return () => {
      controller.onUncertain = undefined
      stop()
    }
  }, [controller])

  return (
    <>
      {notice && notice.generation === controller.activeGeneration && (
        <aside className="global-notice" aria-label="Состояние операции">
          <Notice feedback={notice.feedback} />
          <Button type="text" onClick={() => setNotice(undefined)}>
            Закрыть уведомление
          </Button>
        </aside>
      )}
      {scope && (
        <Workspace
          key={scope.generation}
          scope={scope}
          controller={controller}
          active={screen.kind === 'ready'}
        />
      )}
      {keepLoginForm && (
        <LoginForm
          controller={controller}
          checking={screen.kind === 'checking'}
          hidden={screen.kind === 'unavailable'}
        />
      )}
      {screen.kind === 'checking' && !screen.keepLoginForm && (
        <main className="auth-layout">
          <div className="screen-state" role="status">
            <Spin /> Проверяем сессию…
          </div>
        </main>
      )}
      {screen.kind === 'unavailable' && (
        <main className="auth-layout">
          <section className="screen-state">
            <h1>Не удалось проверить сессию</h1>
            <Notice feedback={{ type: 'error', message: screen.issue }} />
            <Button type="primary" onClick={() => void controller.recheck(true)}>
              Проверить снова
            </Button>
          </section>
        </main>
      )}
    </>
  )
}
