'use client'

import { Suspense, type ReactNode } from 'react'
import { useSearchParams } from 'next/navigation'
import { Navigation } from '@/components/layout/navigation'
import { TabBar } from '@/components/layout/tab-bar'
import { SyncStalenessBanner } from '@/components/sync-staleness-banner'
import { DataSystemSection } from '@/components/settings/data-system-section'
import { GoogleAccountsSection } from '@/components/settings/google-accounts-section'
import { MacDaemonSection } from '@/components/settings/mac-daemon-section'
import {
  SETTINGS_TABS,
  settingsTabFrom,
  settingsTabHref,
  type SettingsTab,
} from '@/components/settings/settings-tabs'
import { TelegramSection } from '@/components/settings/telegram-section'
import { TodoistAccountsSection } from '@/components/settings/todoist-accounts-section'
import { WhatsAppSection } from '@/components/settings/whatsapp-section'

const TABS = SETTINGS_TABS.map(tab => ({ ...tab, href: settingsTabHref(tab.key) }))

// Only the selected tab's content mounts, so a section on another tab fetches nothing.
const TAB_CONTENT: Record<SettingsTab, ReactNode> = {
  google: <GoogleAccountsSection />,
  todoist: <TodoistAccountsSection />,
  telegram: <TelegramSection />,
  whatsapp: <WhatsAppSection />,
  mac: <MacDaemonSection />,
  system: <DataSystemSection />,
}

function SettingsPageContent() {
  const tab = settingsTabFrom(useSearchParams().get('tab'))
  const label = SETTINGS_TABS.find(t => t.key === tab)?.label

  return (
    <div className="min-h-screen bg-gray-50">
      <Navigation />
      <div className="max-w-4xl mx-auto py-6 px-4 sm:px-6 lg:px-8">
        <SyncStalenessBanner />
        <h2 className="mb-4 text-2xl font-bold leading-normal text-gray-900 sm:text-3xl">
          Settings
        </h2>
        <TabBar label="Settings" tabs={TABS} selected={tab} className="mb-6" />
        <div role="tabpanel" aria-label={label}>
          {TAB_CONTENT[tab]}
        </div>
      </div>
    </div>
  )
}

// useSearchParams in a prerendered page needs a Suspense boundary.
export default function SettingsPage() {
  return (
    <Suspense>
      <SettingsPageContent />
    </Suspense>
  )
}
