import { Alert, Button, Checkbox, Modal, Tag, type InputRef } from 'antd'
import { useEffect, useRef, useState, type FormEvent } from 'react'
import {
  api,
  ApiError,
  outcomeUnknown,
  type Revocation,
  type SessionSummary,
} from '../../api/client'
import { failure, Notice, useRetrySeconds, type Feedback } from '../../shared/ui/feedback'
import { formatDate } from '../../shared/lib/format'
import { PasswordInput } from '../../shared/ui/PasswordInput'
import type { Scope, SessionController } from '../auth/session'

export function SessionDialog({
  scope,
  controller,
  open,
  close,
  restoreFocus,
  active,
}: {
  scope: Scope
  controller: SessionController
  open: boolean
  close: () => void
  restoreFocus: () => void
  active: boolean
}) {
  const [sessions, setSessions] = useState<SessionSummary[]>()
  const [selection, setSelection] = useState<string[]>([])
  const [revocation, setRevocation] = useState<'all' | 'selected'>()
  const [feedback, setFeedback] = useState<Feedback>()
  const [busy, setBusy] = useState(false)
  const [secret, setSecret] = useState('')
  const pending = useRef(false)
  const passwordInput = useRef<InputRef>(null)
  const sessionList = useRef<HTMLUListElement>(null)
  const seconds = useRetrySeconds(controller.authRetryAt)

  useEffect(() => {
    if (!active || !open || busy) return
    if (!sessions || revocation) passwordInput.current?.focus({ preventScroll: true })
    else sessionList.current?.focus({ preventScroll: true })
  }, [active, open, busy, sessions, revocation])

  function dismiss() {
    if (pending.current) return
    setSessions(undefined)
    setSelection([])
    setRevocation(undefined)
    setFeedback(undefined)
    setSecret('')
    close()
  }

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!active || pending.current || Date.now() < controller.authRetryAt) return
    const password = new FormData(event.currentTarget).get('password')
    setSecret('')
    if (typeof password !== 'string' || !password) return
    pending.current = true
    setBusy(true)
    setFeedback(undefined)
    try {
      if (!(await controller.ensure(scope))) return
      if (!revocation) {
        const result = await api.sessions(
          scope.id,
          password,
          scope.controller.signal,
          scope.session.filePolicy.requestTimeoutSeconds,
        )
        if (controller.current(scope)) setSessions(result)
        return
      }
      const body: Revocation =
        revocation === 'all'
          ? { scope: 'all', password }
          : { scope: 'selected', sessionIds: selection, password }
      const result = await controller.revoke(scope, body)
      if (!result || !controller.current(scope)) return
      const handled = new Set([...result.revokedIds, ...result.errors.map((entry) => entry.id)])
      setSessions((old) => old?.filter((entry) => !handled.has(entry.id)))
      setSelection([])
      setRevocation(undefined)
      setFeedback({
        type: result.errors.length ? 'warning' : 'success',
        message: `Завершено сессий: ${result.revokedIds.length}. Уже недоступны: ${result.errors.length}.`,
      })
    } catch (error) {
      controller.handleSessionError(scope, error)
      if (!controller.current(scope)) return
      const issue = failure(error)
      controller.rememberAuthLimit(error)
      if (outcomeUnknown(error) && !revocation) {
        await controller.recheck()
      } else if (outcomeUnknown(error)) {
        setSessions(undefined)
        setSelection([])
        setRevocation(undefined)
      }
      if (controller.current(scope) && !(error instanceof ApiError && error.code === 'unknown')) {
        setFeedback(issue)
      }
    } finally {
      pending.current = false
      if (controller.current(scope)) setBusy(false)
    }
  }

  const endingCurrent =
    revocation === 'all' || sessions?.some((entry) => entry.current && selection.includes(entry.id))
  const passwordForm = (!sessions || revocation) && (
    <form
      className="stack-form"
      key={revocation ?? 'list'}
      onSubmit={(event) => void submit(event)}
    >
      <div>
        <label htmlFor="session-password">Текущий пароль</label>
        <PasswordInput
          ref={passwordInput}
          id="session-password"
          name="password"
          autoComplete="current-password"
          value={secret}
          onChange={(event) => setSecret(event.target.value)}
          required
          disabled={busy}
        />
      </div>
      <div className="dialog-actions">
        {revocation && (
          <Button
            disabled={busy}
            onClick={() => {
              setRevocation(undefined)
              setFeedback(undefined)
              setSecret('')
            }}
          >
            Назад
          </Button>
        )}
        <Button
          type="primary"
          htmlType="submit"
          danger={Boolean(revocation)}
          loading={busy}
          disabled={seconds > 0 || !active}
        >
          {revocation ? 'Подтвердить завершение' : 'Показать сессии'}
        </Button>
      </div>
    </form>
  )

  return (
    <Modal
      title="Активные сессии"
      open={active && open}
      footer={null}
      width={640}
      onCancel={dismiss}
      afterClose={() => {
        if (active && !open) restoreFocus()
      }}
      maskClosable={!busy}
      keyboard={!busy}
      closable={!busy}
    >
      <div className="session-dialog">
        <Notice
          feedback={
            feedback ??
            (seconds
              ? { type: 'warning', message: 'Повтор проверки пароля временно ограничен.' }
              : undefined)
          }
          seconds={seconds}
        />
        {!sessions && <p>Подтвердите пароль, чтобы посмотреть свои активные сессии.</p>}
        {sessions && !revocation && (
          <>
            {sessions.length === 0 && <p>Активных сессий в списке нет.</p>}
            <ul
              className="session-list"
              ref={sessionList}
              tabIndex={-1}
              aria-label="Список активных сессий"
            >
              {sessions.map((entry) => (
                <li key={entry.id}>
                  <Checkbox
                    checked={selection.includes(entry.id)}
                    disabled={!active}
                    onChange={({ target }) => {
                      setSelection((old) =>
                        target.checked ? [...old, entry.id] : old.filter((id) => id !== entry.id),
                      )
                    }}
                    aria-label={`Выбрать сессию от ${formatDate(entry.createdAt)}`}
                  >
                    <strong>Вход {formatDate(entry.createdAt)}</strong>
                    {entry.current && <Tag color="blue">Текущая</Tag>}
                  </Checkbox>
                  <div className="session-times">
                    <span>Активность {formatDate(entry.lastSeenAt)}</span>
                    <span>Истекает {formatDate(entry.expiresAt)}</span>
                  </div>
                </li>
              ))}
            </ul>
            <div className="dialog-actions">
              <Button
                danger
                disabled={!selection.length || seconds > 0}
                onClick={() => {
                  setFeedback(undefined)
                  setRevocation('selected')
                }}
              >
                Завершить выбранные
              </Button>
              <Button
                danger
                type="primary"
                disabled={seconds > 0}
                onClick={() => {
                  setFeedback(undefined)
                  setRevocation('all')
                }}
              >
                Завершить все
              </Button>
            </div>
          </>
        )}
        {revocation && (
          <Alert
            type="warning"
            showIcon
            message={
              revocation === 'all'
                ? 'Будут завершены все активные сессии.'
                : `Будет завершено сессий: ${selection.length}.`
            }
            description={endingCurrent ? 'В этой вкладке откроется форма входа.' : undefined}
          />
        )}
        {open && passwordForm}
      </div>
    </Modal>
  )
}
