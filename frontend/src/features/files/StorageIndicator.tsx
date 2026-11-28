import { LoadingOutlined } from '@ant-design/icons'
import type { StorageUsage } from '../../api/client'
import { formatBytes } from '../../shared/lib/format'

const percentage = new Intl.NumberFormat('ru-RU', { style: 'percent', maximumFractionDigits: 1 })
const count = new Intl.NumberFormat('ru-RU')

export function StorageIndicator({ usage, failed }: { usage?: StorageUsage; failed: boolean }) {
  if (!usage) {
    return (
      <p className="caption-meta storage-usage" role="status">
        {failed ? 'Данные хранилища недоступны.' : 'Загружаем данные хранилища…'}
      </p>
    )
  }

  const ratio = usage.usedBytes / usage.quotaBytes
  const percent = ratio > 0 && ratio < 0.001 ? '< 0,1 %' : percentage.format(ratio)
  const occupied = `${formatBytes(usage.usedBytes)} из ${formatBytes(usage.quotaBytes)}`

  return (
    <div className="caption-meta storage-usage">
      <div className="storage-usage-meta">
        <span>
          Занято <strong>{occupied}</strong>
        </span>
        <span>{percent}</span>
      </div>
      <progress
        className="storage-progress"
        aria-label="Заполнение хранилища"
        aria-valuetext={`${percent}, ${occupied}`}
        data-over-quota={usage.usedBytes > usage.quotaBytes}
        max={usage.quotaBytes}
        value={Math.min(usage.usedBytes, usage.quotaBytes)}
      />
      <span>
        {count.format(usage.usedFiles)} из {count.format(usage.quotaFiles)} файлов
      </span>
      {usage.releasingBytes > 0 || usage.releasingFiles > 0 ? (
        <span className="storage-releasing" role="status">
          <LoadingOutlined aria-hidden="true" /> Освобождаем {formatBytes(usage.releasingBytes)}{' '}
          после удаления. Станет занято{' '}
          {formatBytes(Math.max(0, usage.usedBytes - usage.releasingBytes))}
        </span>
      ) : null}
      {failed && <span role="status">Не удалось обновить. Показаны последние данные.</span>}
    </div>
  )
}
