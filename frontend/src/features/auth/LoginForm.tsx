import { FolderOutlined } from '@ant-design/icons'
import { Button, Input } from 'antd'
import { useRef, useState, type FormEvent } from 'react'
import { ApiError } from '../../api/client'
import { failure, Notice, useRetrySeconds, type Feedback } from '../../shared/ui/feedback'
import { PasswordInput } from '../../shared/ui/PasswordInput'
import type { SessionController } from './session'

export function LoginForm({
  controller,
  checking,
  hidden,
}: {
  controller: SessionController
  checking: boolean
  hidden: boolean
}) {
  const [feedback, setFeedback] = useState<Feedback>()
  const [busy, setBusy] = useState(false)
  const [secret, setSecret] = useState('')
  const pending = useRef(false)
  const seconds = useRetrySeconds(controller.authRetryAt)

  async function signIn(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (
      pending.current ||
      controller.snapshot().kind !== 'guest' ||
      controller.authRetryAt > Date.now()
    ) {
      return
    }
    const login = event.currentTarget.elements.namedItem('login')
    const password = event.currentTarget.elements.namedItem('password')
    if (!(login instanceof HTMLInputElement) || !(password instanceof HTMLInputElement)) return
    const value = password.value
    setSecret('')
    if (!value || !login.value.trim()) return
    pending.current = true
    setBusy(true)
    setFeedback(undefined)
    try {
      await controller.signIn(login.value, value)
    } catch (error) {
      controller.rememberAuthLimit(error)
      if (!(error instanceof ApiError && error.code === 'unknown')) setFeedback(failure(error))
      password.focus()
    } finally {
      setBusy(false)
      pending.current = false
    }
  }

  return (
    <main className="auth-layout" hidden={hidden}>
      <section className="auth-panel" aria-labelledby="login-heading">
        <div className="auth-header">
          <div className="auth-icon">
            <FolderOutlined aria-hidden="true" />
          </div>
          <h1 id="login-heading">Вход в хранилище</h1>
          <p>Войдите, чтобы открыть свои файлы.</p>
        </div>
        <Notice
          feedback={
            feedback ??
            (seconds ? { type: 'warning', message: 'Повтор входа временно ограничен.' } : undefined)
          }
          seconds={seconds}
        />
        <form className="stack-form" onSubmit={(event) => void signIn(event)}>
          <div>
            <label htmlFor="login">Логин</label>
            <Input
              id="login"
              name="login"
              autoComplete="username"
              autoCapitalize="none"
              spellCheck={false}
              required
              size="large"
              disabled={busy}
            />
          </div>
          <div>
            <label htmlFor="password">Пароль</label>
            <PasswordInput
              id="password"
              name="password"
              autoComplete="current-password"
              value={secret}
              onChange={(event) => setSecret(event.target.value)}
              required
              size="large"
              disabled={busy}
            />
          </div>
          <Button
            type="primary"
            htmlType="submit"
            size="large"
            block
            loading={busy}
            disabled={checking || seconds > 0}
          >
            Войти
          </Button>
        </form>
      </section>
    </main>
  )
}
