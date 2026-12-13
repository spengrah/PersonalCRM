'use client'

import { useState } from 'react'
import { Button } from '@/components/ui/button'
import { useAcceleratedTime } from '@/hooks/use-accelerated-time'
import { useContactHousehold, useSetContactMailingAddress } from '@/hooks/use-holiday-cards'
import { HouseholdDrawer } from '@/components/occasions/household-drawer'
import {
  EMPTY_ADDRESS,
  cityLine,
  firstName,
  streetLine,
} from '@/components/occasions/household-format'
import { MailingAddressFields } from '@/components/occasions/mailing-address-fields'
import type { MailingAddress as Address } from '@/types/generated/contact'

interface MailingAddressProps {
  contactId: string
  contactName: string
  /** The household drawer's open state, owned by the page so its keyboard handling can stand down. */
  drawerOpen: boolean
  onDrawerOpenChange: (open: boolean) => void
}

/** The contact page's Mailing address row (OCC-023): the household's address, shared by its members. */
export function MailingAddress({
  contactId,
  contactName,
  drawerOpen,
  onDrawerOpenChange,
}: MailingAddressProps) {
  const { currentTime } = useAcceleratedTime()
  const { data, isLoading, error } = useContactHousehold(contactId)
  const save = useSetContactMailingAddress(contactId)
  const [draft, setDraft] = useState<Address | null>(null)
  // The drawer edits the household it was opened on, even if a save there
  // takes this contact out of it, so it closes only when the user closes it.
  const [openedHouseholdId, setOpenedHouseholdId] = useState<string | null>(null)
  const household = data?.household
  const others = household?.contacts.filter(c => c.contact_id !== contactId) ?? []

  return (
    <div className="py-4 sm:py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
      <dt className="text-sm font-medium text-gray-500">Mailing address</dt>
      <dd className="mt-1 space-y-2 text-sm text-gray-900 sm:mt-0 sm:col-span-2">
        {isLoading && <p className="text-gray-500">Loading…</p>}
        {/* Without the household read, "None" and Add address could create a
            second household for a contact that has one. */}
        {error && (
          <p role="alert" className="text-red-700">
            Failed to load the mailing address.
          </p>
        )}
        {!isLoading && !error && draft === null && (
          <>
            {household?.has_address ? (
              <div>
                <div>{streetLine(household.address)}</div>
                <div>{cityLine(household.address)}</div>
                {household.address.country && <div>{household.address.country}</div>}
              </div>
            ) : (
              <p>None</p>
            )}
            {household && others.length > 0 && (
              <p className="text-gray-600">
                Shared with {others.map(c => c.full_name).join(', ')} in household{' '}
                <button
                  type="button"
                  className="inline-flex min-h-11 items-center text-blue-600 hover:text-blue-500 hover:underline sm:inline sm:min-h-0"
                  onClick={() => {
                    setOpenedHouseholdId(household.id)
                    onDrawerOpenChange(true)
                  }}
                >
                  {household.envelope_name}
                </button>
              </p>
            )}
            <button
              type="button"
              className="min-h-11 text-blue-600 hover:text-blue-500 hover:underline sm:min-h-0"
              onClick={() => setDraft(household?.address ?? EMPTY_ADDRESS)}
            >
              {household?.has_address ? 'Edit address' : 'Add address'}
            </button>
            {!household && (
              <p className="text-gray-500">
                Saving puts {firstName(contactName)} in a household of one. You can add others
                later.
              </p>
            )}
          </>
        )}
        {draft !== null && (
          <div className="max-w-lg space-y-3">
            <MailingAddressFields value={draft} onChange={setDraft} />
            {others.length > 0 && (
              <p className="text-gray-600">
                This address is shared with {others.map(c => c.full_name).join(', ')}.
              </p>
            )}
            {!household && (
              <p className="text-gray-500">
                Saving puts {firstName(contactName)} in a household of one. You can add others
                later.
              </p>
            )}
            {save.error && (
              <p role="alert" className="text-red-700">
                {save.error.message}
              </p>
            )}
            <div className="flex gap-3">
              <Button
                className="min-h-11 sm:min-h-0"
                loading={save.isPending}
                onClick={() => save.mutate(draft, { onSuccess: () => setDraft(null) })}
              >
                Save address
              </Button>
              <Button
                variant="outline"
                className="min-h-11 sm:min-h-0"
                onClick={() => setDraft(null)}
              >
                Cancel
              </Button>
            </div>
          </div>
        )}
        {drawerOpen && openedHouseholdId && (
          <HouseholdDrawer
            householdId={openedHouseholdId}
            currentYear={currentTime.getFullYear()}
            showHistory={false}
            onClose={() => onDrawerOpenChange(false)}
          />
        )}
      </dd>
    </div>
  )
}
