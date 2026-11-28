import List from 'rc-virtual-list'
import type { Key, ReactElement } from 'react'
import { useElementHeight } from '../lib/useElementHeight'

export const virtualRowsFrom = 10

export function VirtualList<T>({
  label,
  className,
  items,
  itemKey,
  itemHeight,
  fallbackHeight,
  children,
}: {
  label: string
  className: string
  items: T[]
  itemKey: (item: T) => Key
  itemHeight: number
  fallbackHeight: number
  children: (item: T) => ReactElement
}) {
  const [region, height] = useElementHeight<HTMLDivElement>(fallbackHeight)
  if (items.length < virtualRowsFrom) {
    return (
      <ul className={className} aria-label={label}>
        {items.map(children)}
      </ul>
    )
  }
  return (
    <div ref={region} className={`${className} virtual-list`} role="list" aria-label={label}>
      <List data={items} height={height} itemHeight={itemHeight} itemKey={itemKey}>
        {children}
      </List>
    </div>
  )
}
