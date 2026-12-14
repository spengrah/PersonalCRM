// The Settings page's tabs, in display order. Each tab's address is /settings?tab=<key>.
export const SETTINGS_TABS = [
  { key: 'google', label: 'Google' },
  { key: 'todoist', label: 'Todoist' },
  { key: 'telegram', label: 'Telegram' },
  { key: 'whatsapp', label: 'WhatsApp' },
  { key: 'mac', label: 'Mac Daemon' },
  { key: 'system', label: 'Data & System' },
] as const

export type SettingsTab = (typeof SETTINGS_TABS)[number]['key']

export function settingsTabHref(tab: SettingsTab): string {
  return `/settings?tab=${tab}`
}

// An address naming no tab, or one the page does not know, opens Google.
export function settingsTabFrom(value: string | null): SettingsTab {
  return SETTINGS_TABS.find(tab => tab.key === value)?.key ?? 'google'
}
