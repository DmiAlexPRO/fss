import {
  DeleteOutlined,
  DownloadOutlined,
  FileOutlined,
  InfoCircleOutlined,
  InboxOutlined,
  ReloadOutlined,
} from '@ant-design/icons'
import { useInfiniteQuery, useMutation, useQuery, type InfiniteData } from '@tanstack/react-query'
import { Button, Empty, Modal, Spin, Table, Tag, type TableProps } from 'antd'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  api,
  downloadFailure,
  describe,
  outcomeUnknown,
  type FileMeta,
  type FilePage,
} from '../../api/client'
import { failure, Notice, useRetrySeconds, type Feedback } from '../../shared/ui/feedback'
import { formatBytes, formatDate } from '../../shared/lib/format'
import { useElementHeight } from '../../shared/lib/useElementHeight'
import { virtualRowsFrom } from '../../shared/ui/VirtualList'
import { existingSelection, fileExtension } from './batch'
import {
  filesKey,
  refreshFiles,
  refreshStorage,
  storageKey,
  type Scope,
  type SessionController,
} from '../auth/session'
import { StorageIndicator } from './StorageIndicator'
import { UploadPanel } from './UploadPanel'
import { FileDetails } from './FileDetails'

const fallbackTableHeight = 480
const loadMoreDistance = 240

function loadedFiles(data?: InfiniteData<FilePage, unknown>) {
  const seen = new Set<number>()
  return (data?.pages ?? []).flatMap((page) =>
    page.items.filter((file) => !seen.has(file.id) && seen.add(file.id)),
  )
}

function downloadHref(id: number) {
  return `/api/files/${id}/download`
}

function prettyExtension(name: string) {
  return fileExtension(name).slice(1).toUpperCase()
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
  const [selected, setSelected] = useState<number[]>([])
  const [confirmDelete, setConfirmDelete] = useState(false)
  const [detailsId, setDetailsId] = useState<number>()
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
  const clearFeedback = useCallback(() => setFeedback(undefined), [])
  const clearDownloadIssue = useCallback(() => setDownloadIssue(undefined), [])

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

  const list = useInfiniteQuery({
    queryKey,
    initialPageParam: undefined as string | undefined,
    queryFn: ({ signal, pageParam }) =>
      read(signal, (id, signal, seconds) =>
        api.files(id, { limit: policy.filePageSize, cursor: pageParam }, signal, seconds),
      ),
    getNextPageParam: (page) => page.nextCursor,
  })
  const files = useMemo(() => loadedFiles(list.data), [list.data])
  const storage = useQuery({
    queryKey: storageKey(scope),
    queryFn: ({ signal }) => read(signal, api.storage),
    refetchInterval: (query) => {
      if (!active) return false
      if (query.state.data?.releasingFiles) return 1_000
      return busy ? 3_000 : 30_000
    },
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
    const available = new Set(files.map((file) => file.id))
    setSelected((ids) => existingSelection(ids, available))
  }, [list.data, list.dataUpdatedAt, files])

  const available = new Set(files.map((file) => file.id))
  const selection = existingSelection(selected, available)
  const limitExceeded = selection.length > policy.maxDeleteIds
  const virtualRows = files.length >= virtualRowsFrom || list.hasNextPage
  const [measureRegion, tableHeight] = useElementHeight<HTMLDivElement>(
    fallbackTableHeight,
    '.ant-table-thead',
  )
  const region = useRef<HTMLDivElement | null>(null)
  const tableRegion = useCallback(
    (node: HTMLDivElement | null) => {
      region.current = node
      measureRegion(node)
    },
    [measureRegion],
  )
  const canLoadMore = list.hasNextPage && !list.isFetching && !list.isFetchNextPageError
  const { fetchNextPage } = list

  const loadMoreNear = useCallback(
    (holder: HTMLElement | null | undefined) => {
      if (!holder || !canLoadMore) return
      if (holder.scrollHeight - holder.scrollTop - holder.clientHeight > loadMoreDistance) return
      void fetchNextPage({ cancelRefetch: false })
    },
    [canLoadMore, fetchNextPage],
  )

  useEffect(() => {
    loadMoreNear(region.current?.querySelector<HTMLElement>('.ant-table-tbody-virtual-holder'))
  }, [loadMoreNear, files.length, tableHeight])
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

  function deleteSelected() {
    setConfirmDelete(false)
    void withMutation(async () => {
      const ids = existingSelection(
        selection,
        new Set(
          loadedFiles(
            scope.queryClient.getQueryData<InfiniteData<FilePage, unknown>>(queryKey),
          ).map((file) => file.id),
        ),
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
      width: 240,
      render: (name: string) => (
        <div className="file-name-cell">
          <div className="file-icon">
            <FileOutlined aria-hidden="true" />
          </div>
          <div className="file-name-text">
            <span className="file-name" dir="auto" title={name}>
              {name}
            </span>
            <small>{prettyExtension(name) || 'Без расширения'}</small>
          </div>
        </div>
      ),
    },
    { title: 'Размер', dataIndex: 'fileSize', width: 100, render: formatBytes },
    { title: 'Дата загрузки', dataIndex: 'uploadDate', width: 170, render: formatDate },
    {
      title: 'Антивирус',
      dataIndex: 'antivirusStatus',
      width: 150,
      render: (value: FileMeta['antivirusStatus']) => (
        <Tag className="antivirus-tag" color={value === 'clean' ? 'success' : undefined}>
          {value === 'clean' ? 'Угроз не обнаружено при проверке' : 'Не проверен антивирусом'}
        </Tag>
      ),
    },
    {
      title: 'Действия',
      key: 'actions',
      width: 96,
      align: 'right',
      render: (_, file) => (
        <div className="file-row-actions">
          <Button
            type="text"
            icon={<InfoCircleOutlined aria-hidden="true" />}
            onClick={() => setDetailsId(file.id)}
            aria-label={`Сведения о файле ${file.fileName}`}
          />
          <Button
            type="text"
            icon={<DownloadOutlined aria-hidden="true" />}
            disabled={!active || downloadSeconds > 0}
            onClick={() => void download(file.id)}
            aria-label={`Скачать ${file.fileName}`}
          />
        </div>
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
          loading={list.isFetching && !list.isFetchingNextPage}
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
      <UploadPanel
        scope={scope}
        controller={controller}
        active={active}
        onPublished={() => void reconcile()}
      />

      <div className="file-column">
        <Notice feedback={feedback} seconds={seconds} onClose={clearFeedback} />
        <Notice feedback={downloadIssue} seconds={downloadSeconds} onClose={clearDownloadIssue} />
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
          <div ref={tableRegion} className="table-region" data-virtual={virtualRows}>
            <Table<FileMeta>
              aria-label="Ваши файлы"
              rowKey="id"
              pagination={false}
              virtual={virtualRows}
              scroll={virtualRows ? { y: tableHeight } : undefined}
              dataSource={files}
              onScroll={(event) => loadMoreNear(event.currentTarget)}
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
                columnWidth: 48,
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
            {list.isFetchingNextPage && (
              <div className="list-more" role="status">
                <Spin size="small" />
                Загружаем ещё файлы…
              </div>
            )}
          </div>
        </section>
      </div>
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
      <FileDetails
        file={active ? files.find((file) => file.id === detailsId) : undefined}
        canDownload={active && downloadSeconds === 0}
        onDownload={(id) => void download(id)}
        onClose={() => setDetailsId(undefined)}
      />
    </div>
  )
}
