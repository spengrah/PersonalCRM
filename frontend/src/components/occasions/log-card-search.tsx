'use client'

import { useState } from 'react'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { useHouseholdSearch, useLogReceivedCard } from '@/hooks/use-holiday-cards'
import { memberNames } from './household-format'

interface LogCardSearchProps {
  year: number
  onCreateFromContact: () => void
}

/** "Log a card someone sent you" (OCC-019): find a household or a contact and mark They sent. */
export function LogCardSearch({ year, onCreateFromContact }: LogCardSearchProps) {
  const [query, setQuery] = useState('')
  const [logged, setLogged] = useState<string | null>(null)
  const search = useHouseholdSearch(query)
  const log = useLogReceivedCard()
  // A contact in a household is reached through its household's match.
  const loneContacts = search.data?.contacts.filter(c => !c.household_id) ?? []

  function logCard(target: { household_id?: string; contact_id?: string }, name: string) {
    log.mutate(
      { year, target },
      {
        onSuccess: () => {
          setLogged(name)
          setQuery('')
        },
      }
    )
  }

  return (
    <div className="rounded-lg bg-white p-4 shadow-sm">
      <Input
        id="received-entry"
        type="search"
        label="Log a card someone sent you"
        placeholder="Type a name: household or contact"
        value={query}
        onChange={e => {
          setQuery(e.target.value)
          setLogged(null)
        }}
        className="h-11 max-w-xl text-base sm:text-sm"
      />
      {logged && (
        <p role="status" className="mt-2 text-sm text-green-700">
          Logged a card from {logged}.
        </p>
      )}
      {log.error && (
        <p role="alert" className="mt-2 text-sm text-red-700">
          {log.error.message}
        </p>
      )}
      {query.trim() !== '' && search.data && (
        <ul
          aria-label="Matches"
          className="mt-2 max-w-xl divide-y divide-gray-100 rounded-md border border-gray-200"
        >
          {search.data.households.map(h => (
            <li key={h.id} className="flex items-center justify-between gap-3 px-3 py-2 text-sm">
              <span>
                {h.envelope_name}
                {h.contacts.length > 0 && (
                  <span className="text-gray-500"> · {memberNames(h.contacts)}</span>
                )}
              </span>
              <Button
                variant="ghost"
                size="sm"
                className="min-h-11 shrink-0 bg-blue-50 text-blue-700 hover:bg-blue-100 sm:min-h-9"
                aria-label={`Log card from ${h.envelope_name}`}
                onClick={() => logCard({ household_id: h.id }, h.envelope_name)}
              >
                Log card
              </Button>
            </li>
          ))}
          {loneContacts.map(c => (
            <li key={c.id} className="flex items-center justify-between gap-3 px-3 py-2 text-sm">
              <span>
                {c.full_name} <span className="text-gray-500">· no household</span>
              </span>
              <Button
                variant="ghost"
                size="sm"
                className="min-h-11 shrink-0 bg-blue-50 text-blue-700 hover:bg-blue-100 sm:min-h-9"
                aria-label={`Log card from ${c.full_name}`}
                onClick={() => logCard({ contact_id: c.id }, c.full_name)}
              >
                Log card
              </Button>
            </li>
          ))}
          <li className="px-3 py-2.5 text-sm text-gray-700">
            No household?{' '}
            <button
              type="button"
              className="inline-flex min-h-11 items-center text-blue-700 hover:underline sm:inline sm:min-h-0"
              onClick={onCreateFromContact}
            >
              Create one from a contact
            </button>
          </li>
        </ul>
      )}
    </div>
  )
}
