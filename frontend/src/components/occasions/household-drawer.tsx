'use client'

import { useEffect, useId, useRef, useState } from 'react'
import { X } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import {
  useAdoptAddressCity,
  useHousehold,
  useHouseholdSearch,
  useSaveHousehold,
} from '@/hooks/use-holiday-cards'
import type {
  HolidayCardStateResponse,
  HouseholdMatchResponse,
  HouseholdResponse,
  MailingAddress,
  RelatedContactResponse,
} from '@/types/generated/contact'
import {
  EMPTY_ADDRESS,
  firstName,
  locationCity,
  memberNames,
  proposedEnvelopeName,
} from './household-format'
import { MailingAddressFields } from './mailing-address-fields'

export interface Member {
  contact_id: string
  full_name: string
}

interface HouseholdDrawerProps {
  /** The household to edit, or null to create one. */
  householdId: string | null
  currentYear: number
  onClose: () => void
  /**
   * The year a household created here is Sending for. With onPickExisting, a
   * search that finds an existing household offers it for that year instead
   * of a new one. With contact, a household the contact joins here is
   * Sending for that year too.
   */
  sendingYear?: number
  onPickExisting?: (householdId: string) => void
  /**
   * The contact the editor was opened from on the contact page (OCC-026). In
   * Add mode it is listed as a member, and the join search can add it to an
   * existing household instead.
   */
  contact?: Member
  /** The contact page leaves card history out (OCC-024). */
  showHistory?: boolean
}

/** The household editor (OCC-021): a drawer over the Holiday Cards tab. */
export function HouseholdDrawer({
  householdId,
  currentYear,
  onClose,
  sendingYear,
  onPickExisting,
  contact,
  showHistory = true,
}: HouseholdDrawerProps) {
  const titleId = useId()
  const [id, setId] = useState(householdId)
  // Whether the contact joined the household the drawer now edits; nothing is
  // stored until Save.
  const [joined, setJoined] = useState(false)

  // A modal <dialog> makes the page behind it inert, keeps focus inside it,
  // and returns focus to the opener when it closes. The parent decides whether
  // the drawer is mounted, so Escape and a backdrop click ask it to close.
  const dialogRef = useRef<HTMLDialogElement>(null)
  useEffect(() => {
    const dialog = dialogRef.current
    dialog?.showModal()
    return () => dialog?.close()
  }, [])

  return (
    <dialog
      ref={dialogRef}
      aria-labelledby={titleId}
      onCancel={e => {
        e.preventDefault()
        onClose()
      }}
      className="m-0 h-full max-h-none w-full max-w-none bg-transparent p-0 backdrop:bg-black/30"
    >
      <div
        className="flex h-full justify-end"
        onClick={e => {
          if (e.target === e.currentTarget) onClose()
        }}
      >
        <div className="flex h-full w-full max-w-md flex-col bg-white shadow-xl">
          <div className="flex items-center justify-between border-b border-gray-200 px-5 py-4">
            <h2 id={titleId} className="text-lg font-semibold text-gray-900">
              {id ? 'Edit household' : 'Add household'}
            </h2>
            <button
              type="button"
              onClick={onClose}
              aria-label="Close"
              className="flex h-11 w-11 items-center justify-center rounded-md text-gray-500 hover:bg-gray-100"
            >
              <X className="h-5 w-5" />
            </button>
          </div>
          {/* Keyed by household, so switching households (a create, or a
              join) mounts a new read of the household it switched to. */}
          <HouseholdBody
            key={id ?? 'new'}
            id={id}
            currentYear={currentYear}
            sendingYear={sendingYear}
            onPickExisting={onPickExisting}
            contact={contact}
            joined={joined}
            onJoin={householdToJoin => {
              setId(householdToJoin)
              setJoined(true)
            }}
            showHistory={showHistory}
            onClose={onClose}
            onCreated={created => setId(created.id)}
          />
        </div>
      </div>
    </dialog>
  )
}

/**
 * The drawer's body for one household, or for a new one when id is null. The
 * form opens on a successful read made after this body mounted, never on a
 * cached household another page may have changed since. Once open, it stays
 * open: a failed background refresh never discards the user's edits.
 */
function HouseholdBody({
  id,
  ...formProps
}: { id: string | null } & Omit<HouseholdFormProps, 'initial'>) {
  const { data: household, error, isFetchedAfterMount } = useHousehold(id)
  const fresh = household && isFetchedAfterMount && !error ? household : null
  const [initial, setInitial] = useState<HouseholdResponse | null>(null)
  if (fresh && !initial) setInitial(fresh)

  if (id && !initial) {
    return error ? (
      <p role="alert" className="px-5 py-4 text-sm text-red-700">
        Failed to load the household.
      </p>
    ) : (
      <p className="px-5 py-4 text-sm text-gray-600">Loading household…</p>
    )
  }
  return <HouseholdForm initial={initial} {...formProps} />
}

// What Save does when the editor was opened from the Sending switch. Joining
// names the contact only while the contact is still among the members.
function sendingNote(
  contact: Member,
  members: Member[],
  joinPending: boolean,
  sendingYear: number | undefined
): string {
  if (!joinPending)
    return `Opened from Sending: saving creates this household, Sending in ${sendingYear}. Cancel creates nothing.`
  if (members.some(m => m.contact_id === contact.contact_id))
    return `Opened from Sending: saving adds ${firstName(contact.full_name)} to this household and marks it Sending in ${sendingYear}.`
  return `Opened from Sending: saving marks this household Sending in ${sendingYear}.`
}

interface HouseholdFormProps {
  initial: HouseholdResponse | null
  currentYear: number
  sendingYear?: number
  onPickExisting?: (householdId: string) => void
  contact?: Member
  /** The form edits a household the contact is joining, with the contact added. */
  joined: boolean
  onJoin: (householdId: string) => void
  showHistory: boolean
  onClose: () => void
  onCreated: (household: HouseholdResponse) => void
}

function HouseholdForm({
  initial,
  currentYear,
  sendingYear,
  onPickExisting,
  contact,
  joined,
  onJoin,
  showHistory,
  onClose,
  onCreated,
}: HouseholdFormProps) {
  const envelopeId = useId()
  // The household as the server last returned it: the read the drawer opened
  // with, then each save's or adoption's response.
  const [saved, setSaved] = useState(initial)
  const [members, setMembers] = useState<Member[]>(() => {
    const listed = initial ? membersOf(initial) : []
    // A new household, or one the contact is joining, lists the contact.
    const addContact =
      contact && (!initial || joined) && !listed.some(m => m.contact_id === contact.contact_id)
    return addContact ? [...listed, contact] : listed
  })
  // A new household's envelope name follows its contacts until the user types one.
  const [envelope, setEnvelope] = useState<string | null>(initial ? initial.envelope_name : null)
  const [address, setAddress] = useState<MailingAddress>(initial ? initial.address : EMPTY_ADDRESS)
  const [query, setQuery] = useState('')
  const [joinQuery, setJoinQuery] = useState('')
  // A household the contact is joining stays a proposal until its first save:
  // the form offers no other write on it (the Location offer) before then.
  const [joinPending, setJoinPending] = useState(joined)
  const [keptLocations, setKeptLocations] = useState<string[]>([])
  const [showLocationOffer, setShowLocationOffer] = useState(true)
  const save = useSaveHousehold()
  const adopt = useAdoptAddressCity()
  const search = useHouseholdSearch(query)
  const joinSearch = useHouseholdSearch(contact && !saved ? joinQuery : '')
  // Opened from the contact page's Sending switch: a household created, or
  // joined, here is Sending for the year in the same save.
  const savesSending = sendingYear !== undefined && (!saved || joinPending)

  const envelopeValue = envelope ?? proposedEnvelopeName(members.map(m => m.full_name))
  const memberIds = new Set(members.map(m => m.contact_id))
  const suggestions = (saved?.suggestions ?? []).filter(s => !memberIds.has(s.contact_id))
  const addressUnchanged =
    saved !== null &&
    (Object.keys(address) as (keyof MailingAddress)[]).every(k => address[k] === saved.address[k])
  // The Location offer reads the saved household's stale members, so it shows
  // only while the form holds the saved address.
  const offers =
    showLocationOffer && addressUnchanged && saved && !joinPending
      ? saved.stale.filter(
          s => memberIds.has(s.contact_id) && !keptLocations.includes(s.contact_id)
        )
      : []

  function addMember(member: Member) {
    if (!memberIds.has(member.contact_id)) setMembers([...members, member])
    setQuery('')
  }

  function handleSave() {
    const staleBefore = new Set(saved?.stale.map(s => s.contact_id) ?? [])
    const cityBefore = saved?.address.city ?? ''
    save.mutate(
      {
        id: saved?.id ?? null,
        input: {
          envelope_name: envelopeValue,
          address,
          contact_ids: members.map(m => m.contact_id),
          ...(savesSending && { sending_year: sendingYear }),
        },
      },
      {
        onSuccess: result => {
          // The form now holds what the server stored, trimmed as it was stored.
          setSaved(result)
          setMembers(membersOf(result))
          setEnvelope(result.envelope_name)
          setAddress(result.address)
          setJoinPending(false)
          if (!saved) onCreated(result)
          // A save that changes whether a member's Location contradicts the
          // address keeps the drawer open on the offer: a member newly stale,
          // or a stale member whose contradiction is now with a new city.
          // Only the City field counts: a State edit keeps a dismissed offer dismissed.
          const cityChanged = result.address.city !== cityBefore
          if (result.stale.some(s => cityChanged || !staleBefore.has(s.contact_id))) {
            setKeptLocations([])
            setShowLocationOffer(true)
            return
          }
          onClose()
        },
      }
    )
  }

  return (
    <>
      <div className="flex-1 space-y-6 overflow-y-auto px-5 py-5">
        <div>
          <Input
            id={envelopeId}
            label="Name on envelope"
            value={envelopeValue}
            onChange={e => setEnvelope(e.target.value)}
            helpText="Prefilled from linked contacts. Yours to change."
            className="min-h-11 sm:min-h-0"
          />
        </div>

        <div className="space-y-2">
          <p className="text-sm font-semibold text-gray-900">Contacts in this household</p>
          <ul className="flex flex-wrap gap-2">
            {members.map(m => (
              <li
                key={m.contact_id}
                className="inline-flex items-center gap-1 rounded-full bg-gray-100 py-1 pl-3 pr-1 text-sm text-gray-800"
              >
                {m.full_name}
                <button
                  type="button"
                  aria-label={`Remove ${m.full_name}`}
                  onClick={() => setMembers(members.filter(x => x.contact_id !== m.contact_id))}
                  className="flex h-11 w-11 items-center justify-center rounded-full text-gray-500 hover:bg-gray-200 sm:h-8 sm:w-8"
                >
                  <X className="h-4 w-4" />
                </button>
              </li>
            ))}
          </ul>
          <Input
            aria-label="Add a contact"
            placeholder="Add a contact…"
            value={query}
            onChange={e => setQuery(e.target.value)}
            className="min-h-11 sm:min-h-0"
          />
          {query.trim() !== '' && search.data && (
            <ul className="divide-y divide-gray-100 rounded-md border border-gray-200">
              {!saved &&
                onPickExisting &&
                sendingYear !== undefined &&
                search.data.households.map(h => (
                  <li
                    key={h.id}
                    className="flex items-center justify-between gap-3 px-3 py-1.5 text-sm"
                  >
                    <span>
                      {h.envelope_name} <span className="text-gray-500">· existing household</span>
                    </span>
                    <Button
                      variant="ghost"
                      size="sm"
                      className="min-h-11 shrink-0 sm:min-h-0"
                      aria-label={`Send a card to ${h.envelope_name} in ${sendingYear}`}
                      onClick={() => onPickExisting(h.id)}
                    >
                      Send in {sendingYear}
                    </Button>
                  </li>
                ))}
              {search.data.contacts
                .filter(c => !memberIds.has(c.id))
                .map(c => (
                  <li
                    key={c.id}
                    className="flex items-center justify-between gap-3 px-3 py-1.5 text-sm"
                  >
                    <span>
                      {c.full_name}
                      {c.household_id && c.household_id !== saved?.id && (
                        <span className="text-gray-500"> · moves from {c.envelope_name}</span>
                      )}
                    </span>
                    <Button
                      variant="ghost"
                      size="sm"
                      className="min-h-11 sm:min-h-0"
                      aria-label={`Add ${c.full_name}`}
                      onClick={() => addMember({ contact_id: c.id, full_name: c.full_name })}
                    >
                      Add
                    </Button>
                  </li>
                ))}
              {search.data.contacts.filter(c => !memberIds.has(c.id)).length === 0 && (
                <li className="px-3 py-2 text-sm text-gray-500">No matching contacts</li>
              )}
            </ul>
          )}
          {suggestions.map(s => (
            <div
              key={`${s.member_id}-${s.contact_id}`}
              className="flex items-center justify-between gap-3 rounded-md bg-blue-50 px-3 py-1.5 text-sm text-gray-800"
            >
              <span>
                Suggested: <b>{s.full_name}</b>, {relationText(s)}
                {s.envelope_name && (
                  <span className="text-gray-500"> · moves from {s.envelope_name}</span>
                )}
              </span>
              <Button
                variant="ghost"
                size="sm"
                className="min-h-11 sm:min-h-0"
                aria-label={`Add ${s.full_name}`}
                onClick={() => addMember({ contact_id: s.contact_id, full_name: s.full_name })}
              >
                Add
              </Button>
            </div>
          ))}
        </div>

        {contact && !saved && (
          <JoinExistingHousehold
            contact={contact}
            query={joinQuery}
            onQueryChange={setJoinQuery}
            households={joinQuery.trim() === '' ? undefined : joinSearch.data?.households}
            onJoin={onJoin}
          />
        )}

        <MailingAddressFields value={address} onChange={setAddress}>
          {saved &&
            offers.map(s => (
              <div
                key={s.contact_id}
                className="rounded-md border border-amber-200 bg-amber-50 p-3 text-sm text-amber-900"
              >
                <p>
                  {firstName(s.full_name)}&apos;s Location is <b>{s.location}</b>, but this address
                  is in <b>{saved.location_label}</b>. Update Location?
                </p>
                <div className="mt-2 flex flex-wrap gap-2">
                  <Button
                    size="sm"
                    className="min-h-11 sm:min-h-0"
                    loading={adopt.isPending && adopt.variables?.contactId === s.contact_id}
                    onClick={() =>
                      adopt.mutate(
                        {
                          householdId: saved.id,
                          contactId: s.contact_id,
                          location: saved.location_label,
                        },
                        { onSuccess: setSaved }
                      )
                    }
                  >
                    Set Location to {saved.location_label}
                  </Button>
                  <Button
                    variant="outline"
                    size="sm"
                    className="min-h-11 sm:min-h-0"
                    onClick={() => setKeptLocations([...keptLocations, s.contact_id])}
                  >
                    Keep {locationCity(s.location)}
                  </Button>
                </div>
              </div>
            ))}
          {adopt.error && (
            <p role="alert" className="text-sm text-red-700">
              {adopt.error.message}
            </p>
          )}
        </MailingAddressFields>

        {showHistory && saved && saved.history.length > 0 && (
          <div>
            <p className="mb-2 text-sm font-semibold text-gray-900">History</p>
            <table className="w-full text-sm">
              <thead>
                <tr className="text-left text-xs uppercase tracking-wide text-gray-500">
                  <th scope="col" className="py-1 font-semibold">
                    Year
                  </th>
                  <th scope="col" className="py-1 font-semibold">
                    I sent
                  </th>
                  <th scope="col" className="py-1 font-semibold">
                    They sent
                  </th>
                </tr>
              </thead>
              <tbody className="divide-y divide-gray-100">
                {saved.history.map(h => (
                  <tr key={h.year}>
                    <th scope="row" className="py-1.5 text-left font-normal">
                      {h.year}
                    </th>
                    <td className="py-1.5">{sentText(h)}</td>
                    <td className="py-1.5">{receivedText(h, currentYear)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
      {contact && savesSending && (
        <p className="border-t border-gray-200 bg-blue-50 px-5 py-3 text-sm text-blue-900">
          {sendingNote(contact, members, joinPending, sendingYear)}
        </p>
      )}
      {save.error && (
        <p role="alert" className="px-5 pb-2 text-sm text-red-700">
          {save.error.message}
        </p>
      )}
      <div className="grid grid-cols-2 gap-3 border-t border-gray-200 px-5 py-4">
        <Button variant="outline" className="min-h-11" onClick={onClose}>
          Cancel
        </Button>
        <Button
          className="min-h-11"
          loading={save.isPending}
          disabled={envelopeValue.trim() === ''}
          onClick={handleSave}
        >
          Save
        </Button>
      </div>
    </>
  )
}

/** Add mode from a contact: find an existing household for the contact to join (OCC-026). */
function JoinExistingHousehold({
  contact,
  query,
  onQueryChange,
  households,
  onJoin,
}: {
  contact: Member
  query: string
  onQueryChange: (query: string) => void
  households: HouseholdMatchResponse[] | undefined
  onJoin: (householdId: string) => void
}) {
  const inputId = useId()
  return (
    <div className="space-y-2 rounded-lg border border-gray-200 bg-gray-50 p-3">
      <Input
        id={inputId}
        label="Or join an existing household"
        value={query}
        onChange={e => onQueryChange(e.target.value)}
        placeholder="Search households or people…"
        className="min-h-11 sm:min-h-0"
      />
      {households && (
        <ul className="space-y-2">
          {households.map(h => (
            <li
              key={h.id}
              className="flex flex-col gap-2 rounded-md border border-gray-200 bg-white px-3 py-2 text-sm sm:flex-row sm:items-center sm:justify-between sm:gap-3"
            >
              <div className="min-w-0">
                <p className="font-semibold text-gray-900">{h.envelope_name}</p>
                <p className="text-xs text-gray-500">
                  {[memberNames(h.contacts), h.location_label].filter(Boolean).join(' · ')}
                </p>
              </div>
              <Button
                size="sm"
                className="min-h-11 shrink-0 self-start sm:min-h-0 sm:self-auto"
                onClick={() => onJoin(h.id)}
              >
                Add {firstName(contact.full_name)} here
              </Button>
            </li>
          ))}
          {households.length === 0 && (
            <li className="text-sm text-gray-500">No matching households</li>
          )}
        </ul>
      )}
    </div>
  )
}

const RELATION_TEXT: Record<RelatedContactResponse['relation'], string> = {
  partner_of: 'partner of',
  parent_of: 'parent of',
  child_of: 'child of',
}

function relationText(s: RelatedContactResponse): string {
  return `${RELATION_TEXT[s.relation]} ${firstName(s.member_name)}`
}

function sentText(h: HolidayCardStateResponse): string {
  if (h.sent) return 'Yes'
  return h.sending ? 'Planned' : 'No'
}

function receivedText(h: HolidayCardStateResponse, currentYear: number): string {
  if (h.received) return 'Yes'
  return h.year === currentYear ? '—' : 'No'
}

function membersOf(household: HouseholdResponse): Member[] {
  return household.contacts.map(c => ({ contact_id: c.contact_id, full_name: c.full_name }))
}
