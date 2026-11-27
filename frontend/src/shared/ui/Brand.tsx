import { FolderOutlined } from '@ant-design/icons'

export function Brand() {
  return (
    <div className="brand" aria-label="FSS, файловое хранилище">
      <span className="brand-icon">
        <FolderOutlined aria-hidden="true" />
      </span>
      <span>FSS</span>
    </div>
  )
}
