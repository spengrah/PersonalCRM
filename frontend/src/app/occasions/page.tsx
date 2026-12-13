'use client'

import { Suspense } from 'react'
import Link from 'next/link'
import { useSearchParams } from 'next/navigation'
import { clsx } from 'clsx'
import { Navigation } from '@/components/layout/navigation'
import { BirthdaysTab } from '@/components/occasions/birthdays-tab'
import { HolidayCardsTab } from '@/components/occasions/holiday-cards-tab'

const TABS = [
  { key: 'birthdays', label: 'Birthdays', href: '/occasions?tab=birthdays' },
  { key: 'holiday-cards', label: 'Holiday Cards', href: '/occasions?tab=holiday-cards' },
] as const

function OccasionsPageContent() {
  const params = useSearchParams()
  // An address naming no tab, or one this page does not know, opens Birthdays.
  const tab = params.get('tab') === 'holiday-cards' ? 'holiday-cards' : 'birthdays'

  return (
    <div className="min-h-screen bg-gray-50">
      <Navigation />
      <div className="max-w-7xl mx-auto py-6 px-4 sm:px-6 lg:px-8">
        <h2 className="mb-4 text-2xl font-bold leading-normal text-gray-900 sm:text-3xl">
          Occasions
        </h2>
        <div
          role="tablist"
          aria-label="Occasions"
          className="mb-6 flex gap-1 border-b border-gray-200"
        >
          {TABS.map(({ key, label, href }) => (
            <Link
              key={key}
              role="tab"
              aria-selected={tab === key}
              href={href}
              className={clsx(
                '-mb-px inline-flex min-h-11 items-center border-b-2 px-4 text-sm font-medium sm:min-h-0 sm:py-2',
                tab === key
                  ? 'border-blue-600 text-blue-700'
                  : 'border-transparent text-gray-500 hover:text-gray-700'
              )}
            >
              {label}
            </Link>
          ))}
        </div>
        <div role="tabpanel" aria-label={tab === 'holiday-cards' ? 'Holiday Cards' : 'Birthdays'}>
          {tab === 'holiday-cards' ? <HolidayCardsTab /> : <BirthdaysTab />}
        </div>
      </div>
    </div>
  )
}

// useSearchParams in a prerendered page needs a Suspense boundary.
export default function OccasionsPage() {
  return (
    <Suspense>
      <OccasionsPageContent />
    </Suspense>
  )
}
