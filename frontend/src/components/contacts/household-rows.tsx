'use client'

import { useState, type ReactNode } from 'react'
import Link from 'next/link'
import { useQueryClient } from '@tanstack/react-query'
import { Button } from '@/components/ui/button'
import {
  useAdoptAddressCity,
  useContactHousehold,
  useSetContactMailingAddress,
  useSetHolidayCard,
} from '@/hooks/use-holiday-cards'
import { householdKeys } from '@/lib/query-keys'
import { formatBirthday } from '@/lib/utils'
import { HouseholdDrawer } from '@/components/occasions/household-drawer'
import {
  EMPTY_ADDRESS,
  cityLine,
  firstName,
  locationCity,
  streetLine,
} from '@/components/occasions/household-format'
import { MailingAddressFields } from '@/components/occasions/mailing-address-fields'
import { SendingSwitch } from '@/components/occasions/sending-switch'
import type {
  ContactHouseholdResponse,
  HouseholdResponse,
  MailingAddress as Address,
} from '@/types/generated/contact'

interface HouseholdRowsProps {
  contactId: string
  contactName: string
  location?: string | null
  birthday?: string | null
  /** The household drawer's open state, owned by the page so its keyboard handling can stand down. */
  drawerOpen: boolean
  onDrawerOpenChange: (open: boolean) => void
}

/** What the household drawer edits: the contact's household, or a new one for the contact. */
type DrawerTarget = { kind: 'edit'; householdId: string } | { kind: 'add'; sendingYear?: number }

/**
 * The contact page's Location row (OCC-024) and Occasions row (OCC-025): where
 * the contact lives and with whom, their birthday, and this year's holiday card.
 */
export function HouseholdRows({
  contactId,
  contactName,
  location,
  birthday,
  drawerOpen,
  onDrawerOpenChange,
}: HouseholdRowsProps) {
  const { data, isLoading, error } = useContactHousehold(contactId)
  // The drawer edits what it was opened on, even if a save there takes this
  // contact out of that household, so it closes only when the user closes it.
  const [target, setTarget] = useState<DrawerTarget | null>(null)
  // The inline address editor's draft. Opening the drawer discards it: a save
  // there can change the household or its address, and a draft read before
  // it would overwrite that address with stale fields.
  const [draft, setDraft] = useState<Address | null>(null)
  const openDrawer = (next: DrawerTarget) => {
    setDraft(null)
    setTarget(next)
    onDrawerOpenChange(true)
  }
  // Without the household read, "None" and Add address could create a second
  // household for a contact that has one.
  const status = isLoading ? (
    <p className="text-gray-500">Loading…</p>
  ) : error || !data ? (
    <p role="alert" className="text-red-700">
      Failed to load the household.
    </p>
  ) : null

  return (
    <>
      <Row term="Location">
        <LocationLines
          contactId={contactId}
          contactName={contactName}
          location={location}
          status={status}
          household={data?.household ?? null}
          draft={draft}
          onDraftChange={setDraft}
          onOpenDrawer={openDrawer}
        />
      </Row>
      <Row term="Occasions">
        <dl className="space-y-3">
          {birthday && <Line label="Birthday">{formatBirthday(birthday)}</Line>}
          <Line label="Holiday card">
            {status ??
              (data && (
                <HolidayCardLine
                  contactId={contactId}
                  data={data}
                  onStartHousehold={sendingYear => openDrawer({ kind: 'add', sendingYear })}
                />
              ))}
          </Line>
        </dl>
      </Row>
      {drawerOpen && target && data && (
        <HouseholdDrawer
          householdId={target.kind === 'edit' ? target.householdId : null}
          currentYear={data.card.year}
          sendingYear={target.kind === 'add' ? target.sendingYear : undefined}
          contact={
            target.kind === 'add' ? { contact_id: contactId, full_name: contactName } : undefined
          }
          showHistory={false}
          onClose={() => onDrawerOpenChange(false)}
        />
      )}
    </>
  )
}

function Row({ term, children }: { term: string; children: ReactNode }) {
  return (
    <div className="py-4 sm:py-5 sm:grid sm:grid-cols-3 sm:gap-4 sm:px-6">
      <dt className="text-sm font-medium text-gray-500">{term}</dt>
      <dd className="mt-1 text-sm text-gray-900 sm:mt-0 sm:col-span-2">{children}</dd>
    </div>
  )
}

// A labeled line within a row. At phone width the label stacks above its value.
function Line({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="sm:grid sm:grid-cols-[8rem_minmax(0,1fr)] sm:gap-x-3">
      <dt className="text-xs font-medium text-gray-500 sm:pt-px sm:text-sm sm:font-normal">
        {label}
      </dt>
      <dd className="mt-0.5 text-gray-900 sm:mt-0">{children}</dd>
    </div>
  )
}

const ACTION =
  'inline-flex min-h-11 items-center font-semibold text-blue-600 hover:text-blue-500 hover:underline sm:min-h-0'

function LocationLines({
  contactId,
  contactName,
  location,
  status,
  household,
  draft,
  onDraftChange: setDraft,
  onOpenDrawer,
}: {
  contactId: string
  contactName: string
  location?: string | null
  status: ReactNode
  household: HouseholdResponse | null
  draft: Address | null
  onDraftChange: (draft: Address | null) => void
  onOpenDrawer: (target: DrawerTarget) => void
}) {
  const save = useSetContactMailingAddress(contactId)
  // The disagreement the user answered with Keep. It lives here, not in the
  // offer, so editing the address and cancelling does not bring it back.
  const [keptOffer, setKeptOffer] = useState<string | null>(null)
  const others = household?.contacts.filter(c => c.contact_id !== contactId) ?? []

  return (
    <div className="space-y-3">
      <dl className="space-y-3">
        {location && <Line label="Lives in">{location}</Line>}
        <Line label="Mailing address">
          {status ??
            (draft !== null ? (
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
            ) : household?.has_address ? (
              <div>
                <div>{streetLine(household.address)}</div>
                <div>{cityLine(household.address)}</div>
                {household.address.country && <div>{household.address.country}</div>}
              </div>
            ) : (
              <p className="text-gray-400">None</p>
            ))}
          {draft === null && household && (
            <LocationOffer
              contactId={contactId}
              contactName={contactName}
              household={household}
              hidden={keptOffer}
              onHide={setKeptOffer}
            />
          )}
        </Line>
        {household && (
          <Line label="Household">
            <button
              type="button"
              className={ACTION}
              onClick={() => onOpenDrawer({ kind: 'edit', householdId: household.id })}
            >
              {household.envelope_name}
            </button>
            {others.length > 0 && (
              <p className="text-gray-600">
                with{' '}
                {others.map((c, i) => (
                  <span key={c.contact_id}>
                    {i > 0 && ', '}
                    <Link
                      href={`/contacts/${c.contact_id}`}
                      className="inline-flex min-h-11 items-center text-blue-600 hover:text-blue-500 hover:underline sm:inline sm:min-h-0"
                    >
                      {c.full_name}
                    </Link>
                  </span>
                ))}
              </p>
            )}
          </Line>
        )}
      </dl>
      {!status && draft === null && (
        <div className="flex flex-wrap gap-x-4 sm:pl-[8.75rem]">
          {household ? (
            <button type="button" className={ACTION} onClick={() => setDraft(household.address)}>
              Edit address
            </button>
          ) : (
            <>
              <button type="button" className={ACTION} onClick={() => setDraft(EMPTY_ADDRESS)}>
                Add address
              </button>
              <button
                type="button"
                className={ACTION}
                onClick={() => onOpenDrawer({ kind: 'add' })}
              >
                Set up household
              </button>
            </>
          )}
        </div>
      )}
    </div>
  )
}

// The household editor's Location offer, on the contact page: shown while the
// address's city and the contact's Location disagree. Keep is not stored, so a
// reload offers it again; a new disagreement is offered even after a Keep.
function LocationOffer({
  contactId,
  contactName,
  household,
  hidden,
  onHide: setHidden,
}: {
  contactId: string
  contactName: string
  household: HouseholdResponse
  /** The disagreement the user has answered, which stays hidden. */
  hidden: string | null
  onHide: (disagreement: string) => void
}) {
  const adopt = useAdoptAddressCity()
  const stale = household.stale.find(s => s.contact_id === contactId)
  if (!stale) return null
  // Keyed on the City field, as the household editor's offer is: editing only
  // the State keeps an answered offer hidden.
  const disagreement = `${stale.location}\n${household.address.city.trim()}`
  if (hidden === disagreement) return null

  return (
    <div className="mt-3 rounded-md border border-amber-300 bg-amber-50 p-3 text-amber-900">
      <p>
        {firstName(contactName)} lives in <b>{stale.location}</b>, but this address is in{' '}
        <b>{household.location_label}</b>. Update Lives in?
      </p>
      <div className="mt-2 flex flex-wrap gap-2">
        <Button
          size="sm"
          className="min-h-11 sm:min-h-0"
          loading={adopt.isPending}
          onClick={() =>
            adopt.mutate(
              { householdId: household.id, contactId, location: household.location_label },
              { onSuccess: () => setHidden(disagreement) }
            )
          }
        >
          Set to {household.location_label}
        </Button>
        <Button
          variant="outline"
          size="sm"
          className="min-h-11 sm:min-h-0"
          onClick={() => setHidden(disagreement)}
        >
          Keep {locationCity(stale.location)}
        </Button>
      </div>
      {adopt.error && (
        <p role="alert" className="mt-2 text-red-700">
          {adopt.error.message}
        </p>
      )}
    </div>
  )
}

// This year's holiday card: Sent once I sent is marked, otherwise the
// household's Sending switch. With no household, turning it on opens the
// household editor, which creates the household Sending only on Save.
function HolidayCardLine({
  contactId,
  data,
  onStartHousehold,
}: {
  contactId: string
  data: ContactHouseholdResponse
  onStartHousehold: (sendingYear: number) => void
}) {
  const queryClient = useQueryClient()
  const setCard = useSetHolidayCard()
  const { household, card } = data

  if (card.sent) {
    return (
      <p className="flex items-center gap-2">
        <span aria-hidden="true" className="font-bold text-green-700">
          ✓
        </span>
        Sent in {card.year}
      </p>
    )
  }

  const pending = setCard.isPending ? setCard.variables?.patch.sending : undefined
  const sending = pending ?? card.sending
  return (
    <div>
      <div className="flex items-center gap-3">
        <SendingSwitch
          checked={sending}
          label={`Send a holiday card in ${card.year}`}
          onChange={next => {
            if (!household) {
              onStartHousehold(card.year)
              return
            }
            setCard.mutate(
              { year: card.year, householdId: household.id, patch: { sending: next } },
              {
                // The page shows the stored state at once, before the refetch.
                onSuccess: stored =>
                  queryClient.setQueryData<ContactHouseholdResponse>(
                    householdKeys.forContact(contactId),
                    old => old && { ...old, card: stored }
                  ),
              }
            )
          }}
        />
        <span>
          {sending ? 'Sending' : 'Not sending'} in {card.year}
        </span>
      </div>
      {setCard.error && (
        <p role="alert" className="mt-1 text-red-700">
          {setCard.error.message}
        </p>
      )}
    </div>
  )
}
