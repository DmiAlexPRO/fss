import {
  CaretRightOutlined,
  CloseOutlined,
  CloudUploadOutlined,
  FileOutlined,
  PauseOutlined,
  PlusOutlined,
} from '@ant-design/icons'
import { useQuery } from '@tanstack/react-query'
import { Button, Popconfirm, Progress } from 'antd'
import { useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { api, describe, sendChunk, type Upload } from '../../api/client'
import { formatBytes, formatDate, formatDuration } from '../../shared/lib/format'
import { Notice } from '../../shared/ui/feedback'
import { VirtualList } from '../../shared/ui/VirtualList'
import { refreshStorage, type Scope, type SessionController } from '../auth/session'
import { validateFile } from './batch'
import { fileFingerprint, UploadQueue, type QueueItem, type UploadTransport } from './uploadQueue'

const noItems: readonly QueueItem[] = []
const rowHeight = 66
const pickedRowHeight = 36
const listFallbackHeight = 320
const ignore = () => () => undefined

function uploadsKey(scope: Scope) {
  return ['uploads', scope.id] as const
}

function transport(scope: Scope): UploadTransport {
  const policy = scope.session.filePolicy
  const bound = (signal: AbortSignal) => AbortSignal.any([signal, scope.controller.signal])
  return {
    list: (signal) => api.uploads(scope.id, bound(signal), policy.requestTimeoutSeconds),
    create: (body, signal) =>
      api.createUpload(scope.id, body, bound(signal), policy.requestTimeoutSeconds),
    status: (id, signal) => api.upload(scope.id, id, bound(signal), policy.requestTimeoutSeconds),
    send: (id, offset, body, signal, onProgress) =>
      sendChunk(scope.id, id, offset, body, bound(signal), policy.uploadTimeoutSeconds, onProgress),
    cancel: (id) => api.cancelUpload(scope.id, id, policy.requestTimeoutSeconds),
  }
}

function percentOf(item: QueueItem) {
  if (item.state === 'done') return 100
  const size = item.file.size
  return size === 0 ? 0 : Math.floor((100 * (item.confirmed + item.inFlight)) / size)
}

function itemStatus(item: QueueItem) {
  const size = item.file.size
  const done = item.confirmed + item.inFlight
  const amount = `${formatBytes(done)} из ${formatBytes(size)}`
  switch (item.state) {
    case 'waiting':
      return `В очереди · ${formatBytes(size)}`
    case 'paused':
      return `Пауза · передано ${amount}`
    case 'done':
      return `Загружен · ${formatBytes(size)}`
    case 'failed':
      return item.error ?? 'Не удалось загрузить файл.'
    case 'selected':
      return formatBytes(size)
  }
  if (item.phase === 'preparing') return 'Проверяем, начиналась ли загрузка этого файла раньше…'
  if (item.phase === 'retrying') return `Повторим автоматически · передано ${amount}`
  const parts = [amount]
  if (item.rate > 0) {
    parts.push(`${formatBytes(item.rate)}/с`)
    parts.push(`осталось ≈ ${formatDuration((size - done) / item.rate)}`)
  }
  if (item.resumed) parts.push('продолжено с места обрыва')
  return parts.join(' · ')
}

function QueueRow({ item, queue }: { item: QueueItem; queue: UploadQueue }) {
  const name = item.file.name
  const canResume =
    item.state === 'paused' || (item.state === 'failed' && item.uploadId !== undefined)
  const remove = () => void queue.remove(item.key).catch(() => undefined)
  return (
    <li className="upload-row">
      <span className="upload-row-name" title={name}>
        {name}
      </span>
      <span
        className="upload-row-meta"
        data-error={item.state === 'failed'}
        role="status"
        title={itemStatus(item)}
      >
        {itemStatus(item)}
      </span>
      {item.state !== 'failed' && item.state !== 'waiting' && (
        <Progress
          percent={percentOf(item)}
          size="small"
          showInfo={false}
          status={item.state === 'active' ? 'active' : item.state === 'done' ? 'success' : 'normal'}
        />
      )}
      {item.state !== 'done' && (
        <span className="upload-row-actions">
          {item.state === 'active' && (
            <Button
              type="text"
              size="small"
              icon={<PauseOutlined aria-hidden="true" />}
              onClick={() => queue.pause(item.key)}
              aria-label={`Приостановить ${name}`}
            />
          )}
          {canResume && (
            <Button
              type="text"
              size="small"
              icon={<CaretRightOutlined aria-hidden="true" />}
              onClick={() => queue.resume(item.key)}
              aria-label={`Продолжить ${name}`}
            />
          )}
          {item.uploadId === undefined ? (
            <Button
              type="text"
              size="small"
              icon={<CloseOutlined aria-hidden="true" />}
              onClick={remove}
              aria-label={`Убрать ${name} из загрузки`}
            />
          ) : (
            <Popconfirm
              title="Отменить загрузку?"
              description="Уже переданные данные будут удалены."
              okText="Отменить загрузку"
              cancelText="Нет"
              onConfirm={remove}
            >
              <Button
                type="text"
                size="small"
                icon={<CloseOutlined aria-hidden="true" />}
                aria-label={`Отменить загрузку ${name}`}
              />
            </Popconfirm>
          )}
        </span>
      )}
    </li>
  )
}

function PendingRow({ upload, onCancel }: { upload: Upload; onCancel: () => void }) {
  const percent = upload.fileSize ? Math.floor((100 * upload.receivedBytes) / upload.fileSize) : 0
  return (
    <li className="upload-row">
      <span className="upload-row-name" title={upload.fileName}>
        {upload.fileName}
      </span>
      <span className="upload-row-meta">
        Передано {formatBytes(upload.receivedBytes)} из {formatBytes(upload.fileSize)}
        {upload.expiresAt && ` · будет удалено ${formatDate(upload.expiresAt)}`}
      </span>
      <Progress percent={percent} size="small" showInfo={false} />
      <span className="upload-row-actions">
        <Popconfirm
          title="Отменить загрузку?"
          description="Уже переданные данные будут удалены."
          okText="Отменить загрузку"
          cancelText="Нет"
          onConfirm={onCancel}
        >
          <Button
            type="text"
            size="small"
            icon={<CloseOutlined aria-hidden="true" />}
            aria-label={`Отменить загрузку ${upload.fileName}`}
          />
        </Popconfirm>
      </span>
    </li>
  )
}

export function UploadPanel({
  scope,
  controller,
  active,
  onPublished,
}: {
  scope: Scope
  controller: SessionController
  active: boolean
  onPublished: () => void
}) {
  const policy = scope.session.filePolicy
  const [queue, setQueue] = useState<UploadQueue>()
  const [picking, setPicking] = useState(false)
  const [cancelIssue, setCancelIssue] = useState<string>()
  const picker = useRef<HTMLInputElement>(null)
  const latest = useRef({ onPublished, controller, scope })
  latest.current = { onPublished, controller, scope }

  const pending = useQuery({
    queryKey: uploadsKey(scope),
    queryFn: async ({ signal }) => {
      try {
        return await api.uploads(
          scope.id,
          AbortSignal.any([signal, scope.controller.signal]),
          policy.requestTimeoutSeconds,
        )
      } catch (error) {
        if (!signal.aborted) controller.handleSessionError(scope, error)
        throw error
      }
    },
  })

  useEffect(() => {
    const refresh = () => {
      const { scope } = latest.current
      void scope.queryClient.invalidateQueries({ queryKey: uploadsKey(scope), exact: true })
      void refreshStorage(scope).catch(() => undefined)
    }
    const created = new UploadQueue(transport(scope), {
      chunkBytes: scope.session.filePolicy.uploadChunkBytes,
      validate: (file) => validateFile(file, scope.session.filePolicy),
      fingerprint: fileFingerprint,
      onPublished: () => {
        refresh()
        latest.current.onPublished()
      },
      onChanged: refresh,
      onSessionLost: (error) => latest.current.controller.handleSessionError(scope, error),
    })
    setQueue(created)
    return () => created.dispose()
  }, [scope])

  const items = useSyncExternalStore(queue?.subscribe ?? ignore, queue?.snapshot ?? (() => noItems))
  const selected = items.filter((item) => item.state === 'selected')
  const started = items.filter((item) => item.state !== 'selected')
  const inQueue = new Set(items.map((item) => item.uploadId))
  const unattended = (pending.data ?? []).filter((upload) => !inQueue.has(upload.id))
  const transferring = items.some((item) => item.state === 'active' || item.state === 'waiting')

  useEffect(() => {
    const input = picker.current
    if (!input) return
    const stop = () => setPicking(false)
    input.addEventListener('cancel', stop)
    return () => input.removeEventListener('cancel', stop)
  }, [])

  useEffect(() => {
    if (!transferring) return
    const warn = (event: BeforeUnloadEvent) => event.preventDefault()
    window.addEventListener('beforeunload', warn)
    return () => window.removeEventListener('beforeunload', warn)
  }, [transferring])

  function openPicker() {
    if (!picker.current) return
    picker.current.value = ''
    setPicking(true)
    picker.current.click()
  }

  function addPicked(files: FileList | null) {
    setPicking(false)
    if (files?.length) queue?.add(Array.from(files))
  }

  async function cancelPending(upload: Upload) {
    setCancelIssue(undefined)
    try {
      await api.cancelUpload(scope.id, upload.id, policy.requestTimeoutSeconds)
    } catch (error) {
      controller.handleSessionError(scope, error)
      if (controller.current(scope)) setCancelIssue(describe(error))
    }
    void scope.queryClient.invalidateQueries({ queryKey: uploadsKey(scope), exact: true })
    void refreshStorage(scope).catch(() => undefined)
  }

  return (
    <section className="upload-panel" aria-labelledby="upload-heading">
      <div className="upload-intro">
        <div className="upload-icon">
          <CloudUploadOutlined aria-hidden="true" />
        </div>
        <div>
          <h2 id="upload-heading">Загрузка файлов</h2>
          <p className="caption-meta">
            Любые типы файлов · до {formatBytes(policy.maxFileBytes)} на файл
          </p>
          <p className="caption-meta">
            Файлы передаются частями и продолжаются с места обрыва связи
          </p>
        </div>
      </div>
      <div className="upload-controls">
        <input
          ref={picker}
          type="file"
          multiple
          hidden
          disabled={!active || !queue}
          onChange={(event) => addPicked(event.currentTarget.files)}
        />
        <Button
          icon={<PlusOutlined aria-hidden="true" />}
          loading={picking}
          disabled={!active || !queue}
          onClick={openPicker}
        >
          {picking ? 'Открываем файлы…' : 'Выбрать файлы'}
        </Button>
        <Button
          type="primary"
          icon={<CloudUploadOutlined aria-hidden="true" />}
          onClick={() => queue?.start()}
          disabled={!active || !selected.length}
        >
          Загрузить
        </Button>
      </div>
      {selected.length > 0 && (
        <>
          <div className="upload-queue-heading">
            <span>Выбрано файлов: {selected.length}</span>
            <Button
              type="link"
              size="small"
              onClick={() => selected.forEach(({ key }) => void queue?.remove(key))}
            >
              Очистить
            </Button>
          </div>
          <VirtualList
            label="Файлы для загрузки"
            className="picked-files"
            items={selected}
            itemKey={(item) => item.key}
            itemHeight={pickedRowHeight}
            fallbackHeight={listFallbackHeight}
          >
            {({ key, file }) => (
              <li key={key}>
                <FileOutlined aria-hidden="true" /> <span title={file.name}>{file.name}</span>
                <Button
                  type="text"
                  size="small"
                  className="unpick-file"
                  icon={<CloseOutlined aria-hidden="true" />}
                  onClick={() => void queue?.remove(key)}
                  aria-label={`Убрать ${file.name} из загрузки`}
                />
              </li>
            )}
          </VirtualList>
        </>
      )}
      {queue && started.length > 0 && (
        <>
          <div className="upload-queue-heading">
            <span>Загрузки</span>
            {started.some((item) => item.state === 'done') && (
              <Button type="link" size="small" onClick={() => queue.clearFinished()}>
                Убрать завершённые
              </Button>
            )}
          </div>
          <VirtualList
            label="Загрузки"
            className="upload-queue"
            items={started}
            itemKey={(item) => item.key}
            itemHeight={rowHeight}
            fallbackHeight={listFallbackHeight}
          >
            {(item) => <QueueRow key={item.key} item={item} queue={queue} />}
          </VirtualList>
        </>
      )}
      {unattended.length > 0 && (
        <>
          <div className="upload-queue-heading">
            <span>Незавершённые загрузки</span>
          </div>
          <p className="caption-meta upload-status">
            Чтобы продолжить, выберите тот же файл и нажмите «Загрузить» — передача продолжится с
            места обрыва.
          </p>
          <VirtualList
            label="Незавершённые загрузки"
            className="upload-queue"
            items={unattended}
            itemKey={(upload) => upload.id}
            itemHeight={rowHeight}
            fallbackHeight={listFallbackHeight}
          >
            {(upload) => (
              <PendingRow
                key={upload.id}
                upload={upload}
                onCancel={() => void cancelPending(upload)}
              />
            )}
          </VirtualList>
        </>
      )}
      {cancelIssue && (
        <div className="upload-status">
          <Notice feedback={{ type: 'error', message: cancelIssue }} />
        </div>
      )}
    </section>
  )
}
