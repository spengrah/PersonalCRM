'use client'

import { Suspense } from 'react'
import { useSearchParams } from 'next/navigation'
import { Navigation } from '@/components/layout/navigation'
import { TabBar } from '@/components/layout/tab-bar'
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
        <TabBar label="Occasions" tabs={TABS} selected={tab} className="mb-6" />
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
