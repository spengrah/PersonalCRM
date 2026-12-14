'use client'

import { useEffect, useState } from 'react'
import { useSearchParams } from 'next/navigation'
import {
  CheckSquare,
  Plus,
  Trash2,
  CheckCircle,
  AlertCircle,
  Info,
  RefreshCcw,
  ChevronDown,
} from 'lucide-react'
import { Button } from '@/components/ui/button'
import { SyncBadge, PermissionBadge } from '@/components/settings/sync-badge'
import { settingsTabHref } from '@/components/settings/settings-tabs'
import { useTodoistAccounts, useRevokeTodoistAccount } from '@/hooks/use-todoist-accounts'
import {
  useTodoistSettings,
  useUpdateTodoistSettings,
  useTodoistProjects,
  useTodoistLabels,
} from '@/hooks/use-todoist-settings'
import {
  useSyncStates,
  accountNeedsReconnection,
  getSyncStateForAccount,
} from '@/hooks/use-sync-states'
import { useTriggerSync } from '@/hooks/use-imports'
import { startTodoistOAuthFlow, TodoistAccount } from '@/lib/oauth-api'

function formatDate(dateString: string): string {
  return new Date(dateString).toLocaleDateString(undefined, {
    year: 'numeric',
    month: 'short',
    day: 'numeric',
  })
}

export function TodoistAccountsSection() {
  const searchParams = useSearchParams()
  const { data: accounts, isLoading, error, refetch } = useTodoistAccounts()
  const { data: syncStates } = useSyncStates()
  const revokeMutation = useRevokeTodoistAccount()
  const triggerSyncMutation = useTriggerSync()
  const [isConnecting, setIsConnecting] = useState(false)
  const [syncingSource, setSyncingSource] = useState<string | null>(null)
  const [notification, setNotification] = useState<{
    type: 'success' | 'error'
    message: string
  } | null>(null)

  // Settings state
  const hasAccount = !isLoading && !error && accounts && accounts.length > 0
  const { data: settings, refetch: refetchSettings } = useTodoistSettings(hasAccount)
  const { data: projects, isLoading: projectsLoading } = useTodoistProjects(hasAccount)
  const { data: labels, isLoading: labelsLoading } = useTodoistLabels(hasAccount)
  const updateSettingsMutation = useUpdateTodoistSettings()

  // Local state for selectors
  const [selectedProjectId, setSelectedProjectId] = useState<string>('')
  const [selectedLabelId, setSelectedLabelId] = useState<string>('')

  // Reset local selectors when settings load (adjusting state during render)
  const [syncedSettings, setSyncedSettings] = useState(settings)
  if (settings !== syncedSettings) {
    setSyncedSettings(settings)
    if (settings) {
      setSelectedProjectId(settings.project_id || '')
      setSelectedLabelId(settings.label_id || '')
    }
  }

  // Save settings when selection changes
  const handleProjectChange = async (projectId: string) => {
    setSelectedProjectId(projectId)
    try {
      await updateSettingsMutation.mutateAsync({ project_id: projectId })
      setNotification({ type: 'success', message: 'Project updated successfully' })
    } catch {
      setNotification({ type: 'error', message: 'Failed to update project' })
    }
  }

  const handleLabelChange = async (labelId: string) => {
    setSelectedLabelId(labelId)
    try {
      await updateSettingsMutation.mutateAsync({ label_id: labelId })
      setNotification({ type: 'success', message: 'Label updated successfully' })
    } catch {
      setNotification({ type: 'error', message: 'Failed to update label' })
    }
  }

  const handleTriggerSync = async (accountId: string) => {
    setSyncingSource(`todoist-${accountId}`)
    try {
      await triggerSyncMutation.mutateAsync({ source: 'todoist', accountId })
      setNotification({ type: 'success', message: 'Todoist sync started!' })
      refetchSettings()
    } catch (err) {
      console.error('Todoist sync error:', err)
      setNotification({ type: 'error', message: 'Failed to start sync' })
    } finally {
      setSyncingSource(null)
    }
  }

  // Show the OAuth callback result. Adjusting state during render (keyed on the
  // query string) replaces an effect that only copied URL params into state.
  const paramsKey = searchParams.toString()
  const [handledParamsKey, setHandledParamsKey] = useState<string | null>(null)
  if (paramsKey !== handledParamsKey) {
    setHandledParamsKey(paramsKey)
    const auth = searchParams.get('auth')
    const message = searchParams.get('message')
    if (searchParams.get('provider') === 'todoist') {
      if (auth === 'success') {
        setNotification({ type: 'success', message: 'Todoist account connected successfully!' })
      } else if (auth === 'error') {
        setNotification({
          type: 'error',
          message: message
            ? `Failed to connect: ${message.replace(/_/g, ' ')}`
            : 'Failed to connect Todoist account.',
        })
      }
    }
  }

  // Handle OAuth callback query params
  useEffect(() => {
    const auth = searchParams.get('auth')
    const provider = searchParams.get('provider')

    if (auth && provider === 'todoist') {
      if (auth === 'success') {
        refetch()
      }

      const timeout = setTimeout(() => {
        window.history.replaceState({}, '', settingsTabHref('todoist'))
      }, 500)

      return () => clearTimeout(timeout)
    }
  }, [searchParams, refetch])

  // Auto-dismiss notifications
  useEffect(() => {
    if (notification) {
      const timeout = setTimeout(() => setNotification(null), 5000)
      return () => clearTimeout(timeout)
    }
  }, [notification])

  const handleConnectTodoist = async () => {
    setIsConnecting(true)
    try {
      await startTodoistOAuthFlow()
    } catch {
      setNotification({
        type: 'error',
        message: 'Failed to start Todoist authorization. Please try again.',
      })
      setIsConnecting(false)
    }
  }

  const handleDisconnect = async (account: TodoistAccount) => {
    if (
      !confirm(
        `Disconnect ${account.account_name || account.account_id}? This will revoke access to Todoist for this account.`
      )
    ) {
      return
    }

    try {
      await revokeMutation.mutateAsync(account.id)
      setNotification({
        type: 'success',
        message: `Disconnected ${account.account_name || account.account_id}`,
      })
    } catch {
      setNotification({ type: 'error', message: 'Failed to disconnect account. Please try again.' })
    }
  }

  const showEmptyState = !isLoading && (error || accounts?.length === 0)
  const hasAccounts = !isLoading && !error && accounts && accounts.length > 0
  const isConfigured = settings?.project_id && settings?.label_id

  return (
    <section aria-label="Todoist" className="bg-white rounded-lg shadow-sm border p-6">
      {/* Header */}
      <div className="flex items-center justify-between mb-4">
        <div className="flex items-center space-x-3">
          <CheckSquare className="w-6 h-6 text-red-500" />
          <h2 className="text-xl font-semibold text-gray-900">Todoist</h2>
        </div>
        {hasAccounts && (
          <Button
            onClick={handleConnectTodoist}
            loading={isConnecting}
            size="sm"
            className="flex items-center space-x-1"
          >
            <Plus className="w-4 h-4" />
            <span>Connect Account</span>
          </Button>
        )}
      </div>

      {/* Description */}
      <p className="text-gray-600 mb-6">
        Connect your Todoist account to sync contact cadence tasks.
      </p>

      {/* Notification */}
      {notification && (
        <div
          className={`mb-6 p-4 rounded-lg flex items-start space-x-3 ${
            notification.type === 'success'
              ? 'bg-green-50 border border-green-200'
              : 'bg-red-50 border border-red-200'
          }`}
        >
          {notification.type === 'success' ? (
            <CheckCircle className="w-5 h-5 text-green-600 flex-shrink-0 mt-0.5" />
          ) : (
            <AlertCircle className="w-5 h-5 text-red-600 flex-shrink-0 mt-0.5" />
          )}
          <p
            className={`text-sm ${
              notification.type === 'success' ? 'text-green-800' : 'text-red-800'
            }`}
          >
            {notification.message}
          </p>
        </div>
      )}

      {/* Loading state */}
      {isLoading && (
        <div className="py-12 text-center">
          <div className="animate-spin inline-block w-8 h-8 border-2 border-gray-200 border-t-blue-600 rounded-full mb-3" />
          <p className="text-gray-500">Loading accounts...</p>
        </div>
      )}

      {/* Empty state */}
      {showEmptyState && (
        <div className="py-12 text-center border-2 border-dashed border-gray-200 rounded-lg bg-gray-50">
          <div className="w-16 h-16 mx-auto mb-4 rounded-full bg-gray-100 flex items-center justify-center">
            <CheckSquare className="w-8 h-8 text-gray-400" />
          </div>
          <h3 className="text-lg font-medium text-gray-900 mb-2">No Todoist account connected</h3>
          <p className="text-gray-500 mb-6 max-w-sm mx-auto">
            Connect your Todoist account to start syncing cadence tasks.
          </p>
          <Button onClick={handleConnectTodoist} loading={isConnecting}>
            <Plus className="w-4 h-4 mr-2" />
            Connect Todoist Account
          </Button>
        </div>
      )}

      {/* Accounts list */}
      {hasAccounts && (
        <div className="space-y-4">
          {accounts.map(account => (
            <div key={account.id}>
              {/* Account card */}
              <div className="p-4 rounded-lg border bg-gray-50 border-gray-200">
                <div className="flex items-start justify-between">
                  <div className="flex-1 min-w-0">
                    <div className="flex items-center space-x-2 mb-1">
                      <p className="font-medium text-gray-900 truncate">
                        {account.account_name || account.account_id}
                      </p>
                      {account.created_at && (
                        <span className="text-xs text-gray-500">
                          Connected {formatDate(account.created_at)}
                        </span>
                      )}
                    </div>
                    {account.account_name && account.account_name !== account.account_id && (
                      <p className="text-sm text-gray-600">ID: {account.account_id}</p>
                    )}
                  </div>
                  <div className="flex items-center space-x-2 -mr-2">
                    {accountNeedsReconnection(
                      syncStates,
                      account.account_id,
                      account.updated_at
                    ) && (
                      <Button
                        onClick={handleConnectTodoist}
                        loading={isConnecting}
                        variant="outline"
                        size="sm"
                        className="text-amber-600 border-amber-300 hover:bg-amber-50 hover:border-amber-400"
                      >
                        <RefreshCcw className="w-4 h-4 mr-1" />
                        Reconnect
                      </Button>
                    )}
                    <Button
                      onClick={() => handleDisconnect(account)}
                      loading={revokeMutation.isPending}
                      variant="ghost"
                      size="sm"
                      aria-label={`Disconnect ${account.account_name || account.account_id}`}
                      className="text-red-600 hover:text-red-700 hover:bg-red-50"
                    >
                      <Trash2 className="w-4 h-4" />
                    </Button>
                  </div>
                </div>

                {/* Permissions & Sync section */}
                <div className="mt-4 pt-4 border-t border-gray-200">
                  <p className="text-xs font-medium text-gray-500 uppercase tracking-wide mb-2">
                    Permissions & Sync
                  </p>
                  <div className="flex flex-wrap gap-2">
                    {account.scopes?.includes('data:read_write') && (
                      <PermissionBadge label="Read & Write" />
                    )}
                    <SyncBadge
                      label="Tasks"
                      syncState={getSyncStateForAccount(syncStates, 'todoist', account.account_id)}
                      onSync={() => handleTriggerSync(account.account_id)}
                      loading={syncingSource === `todoist-${account.account_id}`}
                    />
                  </div>
                </div>
              </div>

              {/* Sync Configuration card (separate from account card per design) */}
              <div className="mt-4 p-4 rounded-lg border bg-white border-gray-200">
                <h3 className="text-sm font-semibold text-gray-900 mb-1">Sync Configuration</h3>
                <p className="text-xs text-gray-500 mb-4">
                  Select the Todoist project and label to use for cadence tasks.
                </p>

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
                  {/* Project selector */}
                  <div>
                    <label className="block text-xs font-medium text-gray-600 mb-1">Project</label>
                    <div className="relative">
                      <select
                        value={selectedProjectId}
                        onChange={e => handleProjectChange(e.target.value)}
                        aria-label="Project"
                        disabled={projectsLoading || updateSettingsMutation.isPending}
                        className="w-full px-3 py-2 text-sm border border-gray-200 rounded-md bg-white appearance-none focus:outline-none focus:ring-2 focus:ring-blue-500 focus:border-blue-500 disabled:bg-gray-100 disabled:cursor-not-allowed"
                      >
                        <option value="">Select a project...</option>
                        {projects?.map(project => (
                          <option key={project.id} value={project.id}>
                            {project.name}
                          </option>
                        ))}
                      </select>
                      <ChevronDown className="absolute right-3 top-1/2 -translate-y-1/2 w-4 h-4 text-gray-400 pointer-events-none" />
                    </div>
                  </div>

                  {/* Label selector */}
                  <div>
                    <label className="block text-xs font-medium text-gray-600 mb-1">Label</label>
                    <div className="relative">
                      <select
                        value={selectedLabelId}
                        onChange={e => handleLabelChange(e.target.value)}
                        aria-label="Label"
                        disabled={labelsLoading || updateSettingsMutation.isPending}
                        className="w-full px-3 py-2 text-sm border border-gray-200 rounded-md bg-white appearance-none focus:outline-none focus:ring-2 focus:ring-blue-500 focus:border-blue-500 disabled:bg-gray-100 disabled:cursor-not-allowed"
                      >
                        <option value="">Select a label...</option>
                        {labels?.map(label => (
                          <option key={label.id} value={label.id}>
                            {label.name}
                          </option>
                        ))}
                      </select>
                      <ChevronDown className="absolute right-3 top-1/2 -translate-y-1/2 w-4 h-4 text-gray-400 pointer-events-none" />
                    </div>
                  </div>
                </div>

                {/* Status info */}
                {!isConfigured && (
                  <p className="mt-3 text-xs text-amber-600 bg-amber-50 p-2 rounded">
                    Select both a project and label to enable cadence sync.
                  </p>
                )}
              </div>
            </div>
          ))}
        </div>
      )}

      {/* Setup instructions */}
      <div className="mt-6 p-5 bg-blue-50 border border-blue-100 rounded-lg">
        <div className="flex items-start space-x-3">
          <Info className="w-5 h-5 text-blue-600 flex-shrink-0 mt-0.5" />
          <div>
            <h4 className="font-medium text-blue-900 mb-2">Configuration Required</h4>
            <p className="text-sm text-blue-800 leading-relaxed mb-3">
              To use Todoist integration, configure your Todoist OAuth credentials:
            </p>
            <div className="space-y-2">
              <div className="flex items-center space-x-2">
                <code className="px-2 py-1 bg-blue-100 rounded text-xs font-mono text-blue-900">
                  TODOIST_CLIENT_ID
                </code>
                <span className="text-xs text-blue-700">Your OAuth App Client ID</span>
              </div>
              <div className="flex items-center space-x-2">
                <code className="px-2 py-1 bg-blue-100 rounded text-xs font-mono text-blue-900">
                  TODOIST_CLIENT_SECRET
                </code>
                <span className="text-xs text-blue-700">Your OAuth App Client Secret</span>
              </div>
              <div className="flex items-center space-x-2">
                <code className="px-2 py-1 bg-blue-100 rounded text-xs font-mono text-blue-900">
                  TOKEN_ENCRYPTION_KEY
                </code>
                <span className="text-xs text-blue-700">
                  32-byte hex key (<code className="font-mono">openssl rand -hex 32</code>)
                </span>
              </div>
            </div>
          </div>
        </div>
      </div>
    </section>
  )
}
