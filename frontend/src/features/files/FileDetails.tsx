import { DownloadOutlined } from '@ant-design/icons'
import { Button, Descriptions, Drawer } from 'antd'
import type { FileMeta } from '../../api/client'
import { formatBytes } from '../../shared/lib/format'
import { fileExtension } from './batch'

const exactBytes = new Intl.NumberFormat('ru-RU')
const fullDate = new Intl.DateTimeFormat('ru-RU', {
  day: 'numeric',
  month: 'long',
  year: 'numeric',
  hour: '2-digit',
  minute: '2-digit',
  second: '2-digit',
  timeZoneName: 'short',
})

export function FileDetails({
  file,
  canDownload,
  onDownload,
  onClose,
}: {
  file?: FileMeta
  canDownload: boolean
  onDownload: (id: number) => void
  onClose: () => void
}) {
  return (
    <Drawer
      title="Сведения о файле"
      open={file !== undefined}
      onClose={onClose}
      width={460}
      destroyOnHidden
      extra={
        file && (
          <Button
            icon={<DownloadOutlined aria-hidden="true" />}
            disabled={!canDownload}
            onClick={() => onDownload(file.id)}
          >
            Скачать
          </Button>
        )
      }
    >
      {file && (
        <Descriptions column={1} size="small" bordered className="file-details">
          <Descriptions.Item label="Имя">
            <span dir="auto" className="file-details-name">
              {file.fileName}
            </span>
          </Descriptions.Item>
          <Descriptions.Item label="Расширение">
            {fileExtension(file.fileName) || 'Нет'}
          </Descriptions.Item>
          <Descriptions.Item label="Тип (MIME)">
            {file.mimeType}
            <div className="caption-meta">
              Определён по первым байтам файла и не гарантирует его формат
            </div>
          </Descriptions.Item>
          <Descriptions.Item label="Размер">
            {formatBytes(file.fileSize)} ({exactBytes.format(file.fileSize)} байт)
          </Descriptions.Item>
          <Descriptions.Item label="Загружен">
            {fullDate.format(new Date(file.uploadDate))}
          </Descriptions.Item>
          <Descriptions.Item label="Антивирус">
            {file.antivirusStatus === 'clean'
              ? 'Угроз не обнаружено при проверке'
              : 'Не проверен антивирусом'}
          </Descriptions.Item>
          <Descriptions.Item label="ID">{file.id}</Descriptions.Item>
        </Descriptions>
      )}
    </Drawer>
  )
}
