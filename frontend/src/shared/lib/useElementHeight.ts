import { useCallback, useEffect, useState } from 'react'

export function useElementHeight<T extends HTMLElement>(fallback: number, exclude?: string) {
  const [element, setElement] = useState<T | null>(null)
  const [height, setHeight] = useState<number>()

  useEffect(() => {
    if (!element) return
    const excluded = () => (exclude ? element.querySelector<HTMLElement>(exclude) : null)
    const measure = () => {
      const available = element.clientHeight - (excluded()?.offsetHeight ?? 0)
      setHeight(available > 0 ? Math.floor(available) : undefined)
    }
    measure()
    const observer = new ResizeObserver(measure)
    observer.observe(element)
    const inner = excluded()
    if (inner) observer.observe(inner)
    return () => observer.disconnect()
  }, [element, exclude])

  const ref = useCallback((node: T | null) => setElement(node), [])
  return [ref, height ?? fallback] as const
}
