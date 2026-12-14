'use client'

import { useEffect, useRef } from 'react'
import Link from 'next/link'
import { clsx } from 'clsx'

export interface Tab<K extends string> {
  key: K
  label: string
  href: string
}

interface TabBarProps<K extends string> {
  /** Accessible name of the tab list. */
  label: string
  tabs: readonly Tab<K>[]
  selected: K
  /** Spacing around the bar, which differs by page. */
  className?: string
}

// A page's link-based tab list. Each tab is an address, so the page reads the selected tab
// from the URL and renders its own tab panel. On a narrow screen the list scrolls sideways
// rather than wrapping. The bottom rule is an inset shadow because a scroll container clips
// the -1px overlap a border-based rule needs.
export function TabBar<K extends string>({ label, tabs, selected, className }: TabBarProps<K>) {
  const selectedRef = useRef<HTMLAnchorElement>(null)

  useEffect(() => {
    selectedRef.current?.scrollIntoView({ block: 'nearest', inline: 'nearest' })
  }, [selected])

  return (
    <div
      role="tablist"
      aria-label={label}
      className={clsx(
        'flex gap-1 overflow-x-auto shadow-[inset_0_-1px_0_var(--color-gray-200)]',
        className
      )}
    >
      {tabs.map(tab => (
        <Link
          key={tab.key}
          ref={tab.key === selected ? selectedRef : undefined}
          role="tab"
          aria-selected={tab.key === selected}
          href={tab.href}
          className={clsx(
            'inline-flex min-h-11 shrink-0 items-center whitespace-nowrap border-b-2 px-4 text-sm font-medium sm:min-h-0 sm:py-2',
            tab.key === selected
              ? 'border-blue-600 text-blue-700'
              : 'border-transparent text-gray-500 hover:text-gray-700'
          )}
        >
          {tab.label}
        </Link>
      ))}
    </div>
  )
}
