import { redirect } from 'next/navigation'

import { settingsTabHref } from '@/components/settings/settings-tabs'

// The Mac Daemon page moved into a Settings tab; old links land on that tab.
export default function MacSettingsRedirect() {
  redirect(settingsTabHref('mac'))
}
