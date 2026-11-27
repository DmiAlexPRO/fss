import {
  CloudUploadOutlined,
  DeleteOutlined,
  DownloadOutlined,
  FileOutlined,
  InboxOutlined,
  PlusOutlined,
  ReloadOutlined,
} from '@ant-design/icons'
import { useMutation, useQuery } from '@tanstack/react-query'
import {
  Button,
  Empty,
  Modal,
  Progress,
  Table,
  Tag,
  Upload,
  type TableProps,
  type UploadFile,
} from 'antd'
import { useEffect, useRef, useState } from 'react'
import {
  api,
  downloadFailure,
  describe,
  outcomeUnknown,
  uploadFiles,
  type FileMeta,
  type UploadProgress,
} from '../../api/client'
import { failure, Notice, useRetrySeconds, type Feedback } from '../../shared/ui/feedback'
import { formatBytes, formatDate } from '../../shared/lib/format'
import { existingSelection, fileExtension, validateBatch } from './batch'
import {
  filesKey,
  refreshFiles,
  refreshStorage,
  storageKey,
  type Scope,
  type SessionController,
} from '../auth/session'
import { StorageIndicator } from './StorageIndicator'

function downloadHref(id: number) {
  return `/api/files/${id}/download`
}

function prettyExtension(name: string) {
  return fileExtension(name).slice(1).toUpperCase()
}

function pickFiles(list: UploadFile[]) {
  return list.flatMap((item) => (item.originFileObj ? [item.originFileObj] : []))
}

export function FileWorkspace({
  scope,
  controller,
  active,
}: {
  scope: Scope
  controller: SessionController
  active: boolean
}) {
  const { filePolicy: policy } = scope.session
  const [batch, setBatch] = useState<UploadFile[]>([])
  const [selected, setSelected] = useState<number[]>([])
  const [confirmDelete, setConfirmDelete] = useState(false)
  const [progress, setProgress] = useState<UploadProgress>()
  const [feedback, setFeedback] = useState<Feedback>()
  const [downloadIssue, setDownloadIssue] = useState<Feedback>()
  const [retryAt, setRetryAt] = useState(0)
  const [busy, setBusy] = useState(false)
  const [awaitingReconciliation, setAwaitingReconciliation] = useState(false)
  const reconciliation = useRef(0)
  const actionPending = useRef(false)
  const deleteTrigger = useRef<HTMLButtonElement>(null)
  const refreshButton = useRef<HTMLButtonElement>(null)
  const downloadFrame = useRef<HTMLIFrameElement>(null)
  const seconds = useRetrySeconds(retryAt)
  const downloadRetryAt = downloadIssue?.retryAt ?? 0
  const downloadSeconds = useRetrySeconds(downloadRetryAt)
  const queryKey = filesKey(scope)

  async function read<T>(
    querySignal: AbortSignal,
    get: (id: string, signal: AbortSignal, seconds: number) => Promise<T>,
  ) {
    const signal = AbortSignal.any([querySignal, scope.controller.signal])
    try {
      signal.throwIfAborted()
      const result = await get(scope.id, signal, scope.session.filePolicy.requestTimeoutSeconds)
      signal.throwIfAborted()
      return result
    } catch (error) {
      if (!signal.aborted) controller.handleSessionError(scope, error)
      throw error
    }
  }

  const list = useQuery({ queryKey, queryFn: ({ signal }) => read(signal, api.files) })
  const storage = useQuery({
    queryKey: storageKey(scope),
    queryFn: ({ signal }) => read(signal, api.storage),
    refetchInterval: active ? (busy ? 3_000 : 30_000) : false,
  })
  const upload = useMutation({
    mutationFn: (files: File[]) =>
      uploadFiles(
        scope.id,
        files,
        scope.controller.signal,
        scope.session.filePolicy.uploadTimeoutSeconds,
        (status) => {
          if (controller.current(scope)) setProgress(status)
        },
      ),
  })
  const remove = useMutation({
    mutationFn: async (ids: number[]) => {
      scope.controller.signal.throwIfAborted()
      return api.deleteFiles(
        scope.id,
        ids,
        scope.controller.signal,
        scope.session.filePolicy.requestTimeoutSeconds,
      )
    },
  })

  useEffect(() => {
    if (!list.data) return
    const available = new Set(list.data.map((file) => file.id))
    setSelected((ids) => existingSelection(ids, available))
  }, [list.data, list.dataUpdatedAt])

  const selectedFiles = pickFiles(batch)
  const batchError = validateBatch(selectedFiles, policy)
  const available = new Set(list.data?.map((file) => file.id))
  const selection = existingSelection(selected, available)
  const limitExceeded = selection.length > policy.maxDeleteIds
  const mutationsLocked = !active || busy || seconds > 0 || awaitingReconciliation

  async function reconcile() {
    const attempt = ++reconciliation.current
    if (!(await controller.ensure(scope))) return
    if (attempt !== reconciliation.current) return
    void refreshStorage(scope, true).catch(() => undefined)
    const refreshed = await refreshFiles(scope, true).then(
      () => true,
      () => false,
    )
    if (refreshed && controller.current(scope) && attempt === reconciliation.current) {
      setAwaitingReconciliation(false)
    }
  }

  async function report(error: unknown) {
    controller.handleSessionError(scope, error)
    if (!controller.current(scope)) return
    const issue = failure(error)
    if (issue.retryAt) setRetryAt(issue.retryAt)
    if (outcomeUnknown(error)) {
      setAwaitingReconciliation(true)
      setFeedback({
        type: 'warning',
        message: `Неизвестно, выполнилась ли операция. Проверьте список перед повтором. ${issue.message}`,
      })
      await reconcile()
      return
    }
    setFeedback(issue)
    void refreshStorage(scope).catch(() => undefined)
  }

  async function withMutation(run: () => Promise<void>) {
    if (mutationsLocked || actionPending.current || Date.now() < retryAt) return
    actionPending.current = true
    setBusy(true)
    try {
      if (!(await controller.ensure(scope))) return
      setFeedback(undefined)
      await run()
    } catch (error) {
      await report(error)
    } finally {
      if (controller.current(scope)) setBusy(false)
      actionPending.current = false
    }
  }

  function sendBatch() {
    void withMutation(async () => {
      if (!selectedFiles.length) return
      const issue = validateBatch(selectedFiles, scope.session.filePolicy)
      if (issue) {
        setFeedback({ type: 'error', message: issue })
        return
      }
      setProgress({ kind: 'sending', percent: 0 })
      await upload.mutateAsync(selectedFiles).finally(() => {
        upload.reset()
        if (controller.current(scope)) setProgress(undefined)
      })
      if (!controller.current(scope)) return
      setBatch([])
      setFeedback({ type: 'success', message: 'Файлы загружены. Антивирусная проверка отключена.' })
      await reconcile()
    })
  }

  function deleteSelected() {
    setConfirmDelete(false)
    void withMutation(async () => {
      const ids = existingSelection(
        selection,
        new Set(scope.queryClient.getQueryData<FileMeta[]>(queryKey)?.map((file) => file.id)),
      )
      if (!ids.length) return
      if (ids.length > scope.session.filePolicy.maxDeleteIds) {
        setFeedback({
          type: 'error',
          message: `Можно удалить до ${scope.session.filePolicy.maxDeleteIds} файлов за раз.`,
        })
        return
      }
      const result = await remove.mutateAsync(ids).finally(() => remove.reset())
      if (!controller.current(scope)) return
      const handled = new Set([...result.deletedIds, ...result.errors.map((entry) => entry.id)])
      setSelected((old) => old.filter((id) => !handled.has(id)))
      setFeedback({
        type: result.errors.length ? 'warning' : 'success',
        message: `Удалено файлов: ${result.deletedIds.length}. Недоступно: ${result.errors.length}.`,
      })
      await reconcile()
    })
  }

  async function download(id: number) {
    if (Date.now() < downloadRetryAt) return
    if (!(await controller.ensure(scope)) || !downloadFrame.current) return
    setDownloadIssue(undefined)
    downloadFrame.current.src = downloadHref(id)
  }

  function reportDownloadFailure() {
    const doc = downloadFrame.current?.contentDocument
    if (!downloadFrame.current?.hasAttribute('src') || !controller.current(scope)) return
    if (doc?.URL === 'about:blank') return
    const error = downloadFailure(doc?.body?.textContent ?? '')
    controller.handleSessionError(scope, error)
    if (controller.current(scope)) setDownloadIssue(failure(error))
  }

  const columns: TableProps<FileMeta>['columns'] = [
    {
      title: 'Имя файла',
      dataIndex: 'fileName',
      render: (name: string, file) => (
        <div className="file-name-cell">
          <div className="file-icon">
            <FileOutlined aria-hidden="true" />
          </div>
          <div className="file-name-text">
            <span className="file-name" dir="auto">
              {name}
            </span>
            <small>{prettyExtension(name) || file.mimeType}</small>
          </div>
        </div>
      ),
    },
    { title: 'Размер', dataIndex: 'fileSize', width: 105, render: formatBytes },
    { title: 'Дата загрузки', dataIndex: 'uploadDate', width: 166, render: formatDate },
    {
      title: 'Антивирус',
      dataIndex: 'antivirusStatus',
      width: 223,
      render: (value: FileMeta['antivirusStatus']) => (
        <Tag className="antivirus-tag" color={value === 'clean' ? 'success' : undefined}>
          {value === 'clean' ? 'Угроз не обнаружено при проверке' : 'Не проверен антивирусом'}
        </Tag>
      ),
    },
    {
      title: 'Действия',
      key: 'actions',
      width: 105,
      align: 'right',
      render: (_, file) => (
        <Button
          type="text"
          icon={<DownloadOutlined aria-hidden="true" />}
          disabled={!active || downloadSeconds > 0}
          onClick={() => void download(file.id)}
          aria-label={`Скачать ${file.fileName}`}
        >
          <span className="download-label">Скачать</span>
        </Button>
      ),
    },
  ]

  const listTitle = (
    <div className="files-caption">
      <div className="file-summary">
        <h2 id="files-list-heading">Список файлов</h2>
        <StorageIndicator usage={storage.data} failed={storage.isError} />
      </div>
      <div className="file-actions">
        <Button
          ref={refreshButton}
          icon={<ReloadOutlined aria-hidden="true" />}
          loading={list.isFetching}
          disabled={!active || busy}
          onClick={() => void reconcile()}
        >
          Обновить список
        </Button>
        <Button
          ref={deleteTrigger}
          danger
          icon={<DeleteOutlined aria-hidden="true" />}
          disabled={!selection.length || limitExceeded || mutationsLocked}
          onClick={() => setConfirmDelete(true)}
        >
          Удалить выбранные{selection.length > 0 ? ` (${selection.length})` : ''}
        </Button>
      </div>
    </div>
  )

  return (
    <div className="workspace-content">
      <iframe
        ref={downloadFrame}
        title="Скачивание файла"
        hidden
        sandbox="allow-same-origin allow-downloads"
        onLoad={reportDownloadFailure}
      />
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
              До {policy.maxUploadFiles} файлов и {formatBytes(policy.maxBatchBytes)} за раз
            </p>
          </div>
        </div>
        <div className="upload-controls">
          <Upload
            multiple
            beforeUpload={() => false}
            fileList={batch}
            showUploadList={false}
            disabled={!active || busy}
            onChange={({ fileList }) => setBatch(fileList)}
          >
            <Button icon={<PlusOutlined aria-hidden="true" />} disabled={!active || busy}>
              Выбрать файлы
            </Button>
          </Upload>
          <Button
            type="primary"
            icon={<CloudUploadOutlined aria-hidden="true" />}
            onClick={sendBatch}
            disabled={mutationsLocked || !selectedFiles.length || Boolean(batchError)}
          >
            Загрузить
          </Button>
        </div>
        {batch.length > 0 && (
          <div className="upload-details">
            <ul className="picked-files" aria-label="Файлы для загрузки">
              {batch.map((file) => (
                <li key={file.uid}>
                  <FileOutlined aria-hidden="true" /> <span title={file.name}>{file.name}</span>
                </li>
              ))}
            </ul>
            <Button type="link" onClick={() => setBatch([])} disabled={!active || busy}>
              Очистить
            </Button>
          </div>
        )}
        {batchError && (
          <div className="upload-status">
            <Notice feedback={{ type: 'error', message: batchError }} />
          </div>
        )}
        {progress && (
          <div className="upload-status" role="status" aria-live="polite">
            {progress.kind === 'waiting' ? 'Ждём ответа сервера…' : 'Передаём файлы…'}
            {progress.kind === 'sending' && progress.percent !== undefined && (
              <Progress percent={progress.percent} status="active" />
            )}
          </div>
        )}
      </section>

      <Notice feedback={feedback} seconds={seconds} />
      <Notice feedback={downloadIssue} seconds={downloadSeconds} />
      <section className="file-list" aria-labelledby="files-list-heading">
        {listTitle}
        {limitExceeded && (
          <Notice
            feedback={{
              type: 'error',
              message: `Можно удалить до ${policy.maxDeleteIds} файлов за раз.`,
            }}
          />
        )}
        {list.isError && (
          <Notice
            feedback={{
              type: 'error',
              message: `Не удалось обновить список. ${describe(list.error)}`,
            }}
          />
        )}
        <div className="table-region">
          <Table<FileMeta>
            aria-label="Ваши файлы"
            rowKey="id"
            pagination={false}
            dataSource={list.data}
            columns={columns}
            loading={list.isPending && !list.isError}
            locale={{
              emptyText:
                list.isPending || list.isError ? (
                  <span />
                ) : (
                  <Empty
                    image={<InboxOutlined aria-hidden="true" className="empty-icon" />}
                    description={
                      <div className="empty-body">
                        <strong>Пока нет файлов</strong>
                        <span>Выберите файлы для первой загрузки.</span>
                      </div>
                    }
                  />
                ),
            }}
            rowSelection={{
              selectedRowKeys: selection,
              onChange: (keys) =>
                setSelected(keys.filter((key): key is number => typeof key === 'number')),
              getCheckboxProps: (file) => ({
                disabled: !active || busy,
                'aria-label': `Выбрать ${file.fileName}`,
              }),
              getTitleCheckboxProps: () => ({
                'aria-label': 'Выбрать все файлы',
                disabled: !active || busy,
              }),
            }}
          />
        </div>
      </section>
      <Modal
        title="Удалить выбранные файлы?"
        open={active && confirmDelete}
        destroyOnHidden
        okText="Удалить"
        cancelText="Отмена"
        cancelButtonProps={{ autoFocus: true }}
        okButtonProps={{
          danger: true,
          disabled: !selection.length || limitExceeded || mutationsLocked,
        }}
        onCancel={() => setConfirmDelete(false)}
        onOk={deleteSelected}
        afterClose={() => {
          if (!active) return
          const button = deleteTrigger.current?.disabled
            ? refreshButton.current
            : deleteTrigger.current
          button?.focus({ preventScroll: true })
        }}
      >
        <p>Будет удалено файлов: {selection.length}. Восстановить их из списка невозможно.</p>
      </Modal>
    </div>
  )
}
