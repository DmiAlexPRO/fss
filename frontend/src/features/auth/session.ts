import { QueryClient } from '@tanstack/react-query'
import {
  api,
  ApiError,
  describe,
  outcomeUnknown,
  sessionInvalid,
  type Revocation,
  type RevocationResult,
  type Session,
} from '../../api/client'

const lockName = 'fss-session-cookie-v1'
const channelName = 'fss-session-change-v1'

export type Scope = {
  readonly id: string
  readonly generation: number
  readonly controller: AbortController
  readonly queryClient: QueryClient
  session: Session
}

type Screen =
  | { kind: 'checking'; scope?: Scope; keepLoginForm?: boolean }
  | { kind: 'unavailable'; scope?: Scope; issue: string; keepLoginForm?: boolean }
  | { kind: 'guest' }
  | { kind: 'ready'; scope: Scope }

export function filesKey(scope: Scope) {
  return ['files', scope.id] as const
}

export function storageKey(scope: Scope) {
  return ['storage', scope.id] as const
}

async function refresh(scope: Scope, queryKey: readonly string[], restart: boolean) {
  if (restart) await scope.queryClient.cancelQueries({ queryKey, exact: true })
  scope.controller.signal.throwIfAborted()
  await scope.queryClient.invalidateQueries(
    { queryKey, exact: true },
    { cancelRefetch: false, throwOnError: true },
  )
}

export function refreshFiles(scope: Scope, restart = false) {
  return refresh(scope, filesKey(scope), restart)
}

export function refreshStorage(scope: Scope, restart = false) {
  return refresh(scope, storageKey(scope), restart)
}

function createScope(session: Session, generation: number): Scope {
  return {
    id: session.sessionId,
    generation,
    session,
    controller: new AbortController(),
    queryClient: new QueryClient({
      defaultOptions: {
        queries: {
          retry: false,
          networkMode: 'always',
          staleTime: 0,
          gcTime: 0,
          refetchOnMount: false,
          refetchOnWindowFocus: false,
          refetchOnReconnect: false,
          refetchInterval: false,
        },
        mutations: { retry: false, networkMode: 'always', gcTime: 0 },
      },
    }),
  }
}

async function readSession(signal?: AbortSignal): Promise<Session | null> {
  try {
    return (await api.session(signal)) ?? null
  } catch (error) {
    if (
      error instanceof ApiError &&
      error.status === 401 &&
      error.code === 'authentication_required'
    ) {
      return null
    }
    throw error
  }
}

export function browserSupportsSessions() {
  return (
    window.isSecureContext &&
    (location.protocol === 'https:' || import.meta.env.DEV) &&
    typeof navigator.locks?.request === 'function' &&
    typeof BroadcastChannel === 'function' &&
    typeof AbortSignal.any === 'function'
  )
}

export class SessionController {
  private screen: Screen = { kind: 'checking' }
  private listeners = new Set<() => void>()
  private channel = new BroadcastChannel(channelName)
  private generation = 0
  private credentialRetryAt = 0
  private dirty = false
  private check?: { controller: AbortController; promise: Promise<void>; refresh: boolean }

  snapshot = () => this.screen

  get activeGeneration() {
    return this.generation
  }

  get authRetryAt() {
    return this.credentialRetryAt
  }

  rememberAuthLimit(error: unknown) {
    if (error instanceof ApiError && error.retryAt > this.credentialRetryAt) {
      this.credentialRetryAt = error.retryAt
    }
  }

  subscribe = (listener: () => void) => {
    this.listeners.add(listener)
    return () => this.listeners.delete(listener)
  }

  private show(screen: Screen) {
    this.screen = screen
    for (const listener of this.listeners) listener()
  }

  private scope() {
    return this.screen.kind === 'guest' ? undefined : this.screen.scope
  }

  current(scope: Scope) {
    return this.scope() === scope && !scope.controller.signal.aborted
  }

  requiresCheck() {
    return this.dirty || this.screen.kind === 'checking' || this.screen.kind === 'unavailable'
  }

  private cancelCheck() {
    const check = this.check
    this.check = undefined
    check?.controller.abort()
  }

  private invalidate() {
    const scope = this.scope()
    this.generation++
    this.cancelCheck()
    scope?.controller.abort()
    if (scope) {
      void scope.queryClient.cancelQueries()
      scope.queryClient.clear()
    }
    this.show({ kind: 'checking' })
  }

  private accept(session: Session | null) {
    const previous = this.scope()
    if (previous && previous.id !== session?.sessionId) this.invalidate()
    if (session) {
      const scope =
        previous?.id === session.sessionId ? previous : createScope(session, this.generation)
      scope.session = session
      this.show({ kind: 'ready', scope })
      return scope
    }
    this.show({ kind: 'guest' })
  }

  private announce() {
    this.channel.postMessage('changed')
  }

  recheck = (refresh = false): Promise<void> => {
    if (this.check) {
      this.check.refresh ||= refresh
      return this.check.promise
    }
    const oldScope = this.scope()
    const keepLoginForm =
      this.screen.kind === 'guest' ||
      (this.screen.kind === 'unavailable' && this.screen.keepLoginForm)
    const controller = new AbortController()
    const generation = this.generation
    const check = { controller, refresh, promise: Promise.resolve() }
    this.check = check
    this.dirty = false
    this.show({ kind: 'checking', scope: oldScope, keepLoginForm })
    check.promise = (async () => {
      let session: Session | null
      try {
        session = await readSession(controller.signal)
      } catch (error) {
        if (this.check === check && generation === this.generation) {
          this.check = undefined
          this.show({ kind: 'unavailable', scope: oldScope, issue: describe(error), keepLoginForm })
        }
        return
      }
      if (this.check !== check || generation !== this.generation) return
      this.check = undefined
      const scope = this.accept(session)
      if (oldScope && oldScope !== scope) this.announce()
      if (scope && oldScope === scope && check.refresh) {
        await Promise.allSettled([refreshFiles(scope), refreshStorage(scope)])
      }
    })()
    return check.promise
  }

  start() {
    const foreground = () => {
      if (document.visibilityState === 'visible') void this.recheck(true)
    }
    const resumed = (event: PageTransitionEvent) => {
      if (event.persisted) foreground()
    }
    const markDirty = () => {
      this.dirty = true
    }
    const remote = (event: MessageEvent<unknown>) => {
      if (event.data !== 'changed') return
      this.invalidate()
      foreground()
    }
    this.channel.addEventListener('message', remote)
    document.addEventListener('visibilitychange', foreground)
    window.addEventListener('focus', foreground)
    window.addEventListener('online', markDirty)
    window.addEventListener('pagehide', this.onPageHide)
    window.addEventListener('pageshow', resumed)
    foreground()
    return () => {
      document.removeEventListener('visibilitychange', foreground)
      window.removeEventListener('online', markDirty)
      window.removeEventListener('pagehide', this.onPageHide)
      window.removeEventListener('pageshow', resumed)
      this.channel.removeEventListener('message', remote)
      this.channel.close()
      this.invalidate()
      window.removeEventListener('focus', foreground)
    }
  }

  private onPageHide = () => this.invalidate()

  async ensure(scope: Scope): Promise<boolean> {
    if (!this.current(scope)) return false
    if (this.requiresCheck()) await this.recheck()
    return this.current(scope) && this.screen.kind === 'ready'
  }

  handleSessionError(scope: Scope, error: unknown) {
    if (!this.current(scope) || !sessionInvalid(error)) return
    this.invalidate()
    this.announce()
    if (document.visibilityState === 'visible') void this.recheck()
  }

  private async cookieOperation<T>(
    scope: Scope | undefined,
    perform: () => Promise<T>,
    resultingSession: (result: T) => Session | null | undefined,
  ): Promise<T | undefined> {
    const generation = this.generation
    return navigator.locks.request(lockName, async () => {
      if (generation !== this.generation) return
      if (scope ? !this.current(scope) : this.screen.kind !== 'guest') return
      let current: Session | null
      try {
        current = await readSession()
      } catch (error) {
        if (generation !== this.generation) return
        this.cancelCheck()
        this.show({ kind: 'unavailable', scope, issue: describe(error) })
        throw error
      }
      if (generation !== this.generation) return
      this.dirty = false
      if ((current?.sessionId ?? undefined) !== scope?.id) {
        this.invalidate()
        this.accept(current)
        this.announce()
        return
      }

      let result: T
      try {
        result = await perform()
      } catch (error) {
        const uncertain = outcomeUnknown(error)
        const localOperation = generation === this.generation
        if (uncertain || sessionInvalid(error)) {
          if (generation === this.generation && sessionInvalid(error)) this.invalidate()
          this.cancelCheck()
          this.announce()
          await this.recheck()
        }
        if (uncertain) {
          const requestId = error instanceof ApiError ? error.requestId : undefined
          const issue = new ApiError(
            0,
            'unknown',
            'Неизвестно, выполнилась ли операция. Проверьте состояние сессии.',
            requestId,
          )
          if (localOperation) this.onUncertain?.(issue, this.generation)
          throw issue
        }
        throw error
      }

      const next = resultingSession(result)
      if (next !== undefined) {
        const stillCurrent = generation === this.generation
        this.invalidate()
        this.announce()
        if (stillCurrent) this.accept(next)
        else await this.recheck()
      }
      return result
    })
  }

  onUncertain?: (error: ApiError, generation: number) => void

  signIn(login: string, password: string) {
    return this.cookieOperation(
      undefined,
      () => api.signIn(login, password),
      (session) => session,
    )
  }

  signOut(scope: Scope) {
    return this.cookieOperation(
      scope,
      () => api.signOut(scope.id, scope.session.filePolicy.requestTimeoutSeconds),
      () => null,
    )
  }

  revoke(scope: Scope, data: Revocation): Promise<RevocationResult | undefined> {
    return this.cookieOperation(
      scope,
      () => api.revoke(scope.id, data, scope.session.filePolicy.requestTimeoutSeconds),
      (result) => (result.currentSessionRevoked ? null : undefined),
    )
  }
}
