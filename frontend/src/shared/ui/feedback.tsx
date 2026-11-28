import { Alert } from 'antd'
import { useEffect, useState } from 'react'
import { ApiError, describe } from '../../api/client'

export type Feedback = { type: 'success' | 'error' | 'warning'; message: string; retryAt?: number }

export function failure(error: unknown): Feedback {
  return {
    type: 'error',
    message: describe(error),
    retryAt: error instanceof ApiError ? error.retryAt : undefined,
  }
}

export function useRetrySeconds(retryAt = 0) {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    if (retryAt <= Date.now()) return
    setNow(Date.now())
    const timer = window.setInterval(() => {
      setNow(Date.now())
      if (retryAt <= Date.now()) window.clearInterval(timer)
    }, 250)
    return () => window.clearInterval(timer)
  }, [retryAt])
  return Math.max(0, Math.ceil((retryAt - now) / 1000))
}

const successVisibleMs = 6_000

export function Notice({
  feedback,
  seconds,
  onClose,
}: {
  feedback?: Feedback
  seconds?: number
  onClose?: () => void
}) {
  useEffect(() => {
    if (feedback?.type !== 'success' || !onClose) return
    const timer = window.setTimeout(onClose, successVisibleMs)
    return () => window.clearTimeout(timer)
  }, [feedback, onClose])

  if (!feedback) return null
  return (
    <Alert
      type={feedback.type}
      showIcon
      role={feedback.type === 'error' ? 'alert' : 'status'}
      message={feedback.message}
      description={seconds ? `Повтор доступен через ${seconds} с.` : undefined}
      closable={onClose ? { 'aria-label': 'Закрыть уведомление' } : false}
      onClose={onClose}
    />
  )
}
