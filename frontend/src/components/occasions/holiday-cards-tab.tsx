'use client'

import { useCallback, useEffect, useState } from 'react'
import Link from 'next/link'
import { useRouter, useSearchParams } from 'next/navigation'
import { useIsMutating } from '@tanstack/react-query'
import { ChevronLeft, ChevronRight } from 'lucide-react'
import { clsx } from 'clsx'
import { Button } from '@/components/ui/button'
import { useAcceleratedTime } from '@/hooks/use-accelerated-time'
import {
  useExportHolidayCards,
  useHolidayCardYear,
  useMarkAllHolidayCardsSent,
  useSetHolidayCard,
  setHolidayCardMutationKey,
} from '@/hooks/use-holiday-cards'
import type {
  HolidayCardExportResponse,
  HolidayCardPatchRequest,
  HolidayCardRowResponse,
} from '@/types/generated/contact'
import { downloadCsv, ExportDialog } from './export-dialog'
import { HouseholdDrawer } from './household-drawer'
import { cityLine, staleLabel, streetLine } from './household-format'
import { LogCardSearch } from './log-card-search'

const FILTERS = [
  { key: 'all', label: 'All', test: () => true },
  { key: 'sending', label: 'Sending', test: (r: HolidayCardRowResponse) => r.sending },
  { key: 'not-sending', label: 'Not sending', test: (r: HolidayCardRowResponse) => !r.sending },
  {
    key: 'needs-address',
    label: 'Needs address',
    test: (r: HolidayCardRowResponse) => r.sending && (!r.has_address || r.stale.length > 0),
  },
  {
    key: 'they-sent-not-me',
    label: "They sent, I'm not",
    test: (r: HolidayCardRowResponse) => r.received && !r.sending,
  },
] as const

const YEAR_BUTTON =
  'flex h-11 w-11 items-center justify-center rounded-md border border-gray-300 bg-white text-gray-700 hover:bg-gray-50 disabled:pointer-events-none disabled:text-gray-300 sm:h-9 sm:w-9'

type FilterKey = (typeof FILTERS)[number]['key']

// The drawer is closed, open on a household, or open on a new one.
type DrawerState = { kind: 'closed' } | { kind: 'edit'; id: string } | { kind: 'new' }

function lastYearText(r: HolidayCardRowResponse): string {
  const parts = [r.last_year_sent && 'I sent', r.last_year_received && 'They sent'].filter(Boolean)
  return parts.length > 0 ? parts.join(' · ') : '—'
}

/** A current year the server reported, and when it was read. */
interface YearReport {
  year: number
  at: number
}

/** The Holiday Cards tab of the Occasions page (OCC-018 to OCC-022). */
export function HolidayCardsTab() {
  const { systemTime, systemTimeUpdatedAt, error: clockError, refetch } = useAcceleratedTime()
  const params = useSearchParams()
  // The current year is always the server's (OCC-006), so the list opens on
  // the year the server writes and never asks for one it refuses. It comes
  // from whichever server answer is newest: the clock, whose current_time
  // carries the server's own offset, or a year list's current_year.
  const [listReport, setListReport] = useState<YearReport | null>(null)
  // A cached list read before New Year must not replace a newer report.
  const keepNewest = useCallback(
    (report: YearReport) => setListReport(prev => (prev && prev.at >= report.at ? prev : report)),
    []
  )
  if (!systemTime) {
    if (!clockError) return <p className="text-sm text-gray-600">Loading…</p>
    return (
      <div role="alert" className="space-y-2 text-sm text-red-700">
        <p>Could not read the server&apos;s clock, so the current year is unknown.</p>
        <Button variant="outline" className="min-h-11 sm:min-h-10" onClick={() => void refetch()}>
          Retry
        </Button>
      </div>
    )
  }
  const clockYear = Number.parseInt(systemTime.current_time.slice(0, 4), 10)
  const currentYear =
    listReport && listReport.at > systemTimeUpdatedAt ? listReport.year : clockYear
  // ?year= opens a past year. A missing or unreadable year, or one after the
  // current year, opens the current year.
  const requested = Number.parseInt(params.get('year') ?? '', 10)
  const year =
    Number.isInteger(requested) && requested >= 1900
      ? Math.min(requested, currentYear)
      : currentYear
  return <HolidayCardsYear year={year} currentYear={currentYear} onReport={keepNewest} />
}

function HolidayCardsYear({
  year,
  currentYear,
  onReport,
}: {
  year: number
  currentYear: number
  onReport: (report: YearReport) => void
}) {
  const [filter, setFilter] = useState<FilterKey>('all')
  const [drawer, setDrawer] = useState<DrawerState>({ kind: 'closed' })
  const [exported, setExported] = useState<HolidayCardExportResponse | null>(null)
  const router = useRouter()
  const { data, dataUpdatedAt, isLoading, isFetching, error } = useHolidayCardYear(year)
  // Each year list carries the server's current year; a newer one than the
  // clock's corrects the selection above.
  const reportedYear = data?.current_year
  useEffect(() => {
    if (reportedYear !== undefined) onReport({ year: reportedYear, at: dataUpdatedAt })
  }, [reportedYear, dataUpdatedAt, onReport])
  const lastYear = currentYear
  const goToYear = (next: number) => router.replace(`/occasions?tab=holiday-cards&year=${next}`)
  const setCard = useSetHolidayCard()
  const markAll = useMarkAllHolidayCardsSent()
  const exportYear = useExportHolidayCards()
  // Mark all sent and Export wait for row changes still in flight and the
  // refetch after them, so they act on the state the screen shows.
  const cardsPending = useIsMutating({ mutationKey: setHolidayCardMutationKey }) > 0 || isFetching

  const rows = data?.rows ?? []
  // Totals come from the same rows the filters count, so the two always agree.
  const totals = data && totalsOf(rows)
  // Mark all sent marks every Sending household with an address not yet marked.
  const markable = rows.filter(r => r.sending && r.has_address && !r.sent).length
  const activeFilter = FILTERS.find(f => f.key === filter) ?? FILTERS[0]
  const visible = rows.filter(activeFilter.test)

  function patch(row: HolidayCardRowResponse, change: HolidayCardPatchRequest) {
    setCard.mutate({ year, householdId: row.household_id, patch: change })
  }

  function handleMarkAll() {
    if (confirm(`Mark ${markable} household${markable === 1 ? '' : 's'} as sent for ${year}?`)) {
      markAll.mutate(year)
    }
  }

  function handleExport() {
    exportYear.mutate(year, {
      onSuccess: result => {
        downloadCsv(result)
        setExported(result)
      },
    })
  }

  const exportButton = (className: string) => (
    <Button
      className={className}
      loading={exportYear.isPending}
      disabled={cardsPending}
      onClick={handleExport}
    >
      Export CSV
    </Button>
  )

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          <button
            type="button"
            aria-label="Previous year"
            className={YEAR_BUTTON}
            disabled={year <= 1900}
            onClick={() => goToYear(year - 1)}
          >
            <ChevronLeft className="h-5 w-5" />
          </button>
          <span className="min-w-14 text-center text-xl font-bold text-gray-900" aria-live="polite">
            {year}
          </span>
          <button
            type="button"
            aria-label="Next year"
            className={YEAR_BUTTON}
            disabled={year >= lastYear}
            onClick={() => goToYear(year + 1)}
          >
            <ChevronRight className="h-5 w-5" />
          </button>
        </div>
        {totals && (
          <p className="text-sm text-gray-700 sm:hidden">
            Sending {totals.sending} · Addressed {totals.addressed} · Sent {totals.sent} · They sent{' '}
            {totals.received}
          </p>
        )}
        <div className="flex w-full flex-wrap gap-2 sm:w-auto">
          <Button
            variant="outline"
            className="min-h-11 flex-1 sm:min-h-10 sm:flex-none"
            onClick={() => setDrawer({ kind: 'new' })}
          >
            Add household
          </Button>
          <Button
            variant="outline"
            className="min-h-11 flex-1 sm:min-h-10 sm:flex-none"
            loading={markAll.isPending}
            disabled={cardsPending || markable === 0}
            onClick={handleMarkAll}
          >
            Mark all sent
          </Button>
          <div className="hidden sm:block">{exportButton('min-h-10')}</div>
        </div>
      </div>

      {totals && (
        <dl className="hidden grid-cols-4 gap-3 sm:grid">
          <Total label="Sending" value={totals.sending} />
          <Total label="Addressed" value={totals.addressed} of={totals.sending} />
          <Total label="Sent" value={totals.sent} />
          <Total label="They sent" value={totals.received} />
        </dl>
      )}

      <LogCardSearch
        key={year}
        year={year}
        onCreateFromContact={() => setDrawer({ kind: 'new' })}
      />

      {(markAll.error || setCard.error || exportYear.error) && (
        <p role="alert" className="text-sm text-red-700">
          {(markAll.error ?? setCard.error ?? exportYear.error)?.message}
        </p>
      )}

      <section className="rounded-lg bg-white shadow-sm">
        <div
          role="tablist"
          aria-label="Filter households"
          className="flex gap-1 overflow-x-auto whitespace-nowrap border-b border-gray-200 px-3 py-2.5 sm:flex-wrap"
        >
          {FILTERS.map(f => (
            <button
              key={f.key}
              type="button"
              role="tab"
              aria-selected={filter === f.key}
              onClick={() => setFilter(f.key)}
              className={clsx(
                'h-11 shrink-0 rounded-full px-3 text-sm font-medium sm:h-9 sm:rounded-md',
                filter === f.key ? 'bg-blue-50 text-blue-700' : 'text-gray-600 hover:bg-gray-100'
              )}
            >
              {f.label} <span className="opacity-75">{rows.filter(f.test).length}</span>
            </button>
          ))}
        </div>

        {isLoading && <p className="px-4 py-6 text-sm text-gray-600">Loading households…</p>}
        {error && (
          <p role="alert" className="px-4 py-6 text-sm text-red-700">
            Failed to load holiday cards.
          </p>
        )}
        {data && rows.length === 0 && (
          <p className="px-4 py-6 text-sm text-gray-600">
            No households on the {year} list yet. Add a household, or log a card someone sent you.
          </p>
        )}

        {visible.length > 0 && (
          <>
            <div className="hidden overflow-x-auto sm:block">
              <table className="w-full text-sm">
                <thead className="bg-gray-50 text-left text-xs font-semibold uppercase tracking-wide text-gray-600">
                  <tr>
                    <th scope="col" className="w-[26%] px-4 py-3">
                      Household
                    </th>
                    <th scope="col" className="w-[30%] px-4 py-3">
                      Mailing address
                    </th>
                    <th scope="col" className="w-[14%] px-4 py-3">
                      {year - 1}
                    </th>
                    <th scope="col" className="w-[12%] px-4 py-3">
                      Sending
                    </th>
                    <th scope="col" className="w-[9%] px-4 py-3">
                      I sent
                    </th>
                    <th scope="col" className="w-[9%] px-4 py-3">
                      They sent
                    </th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-gray-200">
                  {visible.map(r => (
                    <tr key={r.household_id} className="align-top">
                      <th scope="row" className="px-4 py-3 text-left font-normal">
                        <HouseholdName
                          row={r}
                          onOpen={() => setDrawer({ kind: 'edit', id: r.household_id })}
                        />
                      </th>
                      <td className="px-4 py-3">
                        <AddressCell
                          row={r}
                          onAdd={() => setDrawer({ kind: 'edit', id: r.household_id })}
                        />
                      </td>
                      <td className="px-4 py-3 text-gray-600">{lastYearText(r)}</td>
                      <td className="px-4 py-3">
                        <SendingSwitch row={r} onChange={sending => patch(r, { sending })} />
                      </td>
                      <td className="px-4 py-3">
                        <CardCheckbox
                          label={`Sent to ${r.envelope_name}`}
                          checked={r.sent}
                          disabled={!r.sending}
                          onChange={sent => patch(r, { sent })}
                        />
                      </td>
                      <td className="px-4 py-3">
                        <CardCheckbox
                          label={`Card from ${r.envelope_name}`}
                          checked={r.received}
                          onChange={received => patch(r, { received })}
                        />
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>

            <ul className="divide-y divide-gray-200 sm:hidden">
              {visible.map(r => (
                <li key={r.household_id}>
                  <article className="space-y-2 px-4 py-4">
                    <div className="flex items-start justify-between gap-3">
                      <HouseholdName
                        row={r}
                        onOpen={() => setDrawer({ kind: 'edit', id: r.household_id })}
                      />
                      <span className="shrink-0 text-xs text-gray-500">
                        {year - 1}: {lastYearText(r)}
                      </span>
                    </div>
                    <AddressCell
                      row={r}
                      oneLine
                      onAdd={() => setDrawer({ kind: 'edit', id: r.household_id })}
                    />
                    <div className="flex flex-wrap items-center gap-x-4 gap-y-1">
                      <label className="flex min-h-11 items-center gap-2 text-sm text-gray-800">
                        <SendingSwitch row={r} onChange={sending => patch(r, { sending })} />
                        Sending
                      </label>
                      <label className="flex min-h-11 items-center gap-2 text-sm text-gray-800">
                        <CardCheckbox
                          label={`Sent to ${r.envelope_name}`}
                          checked={r.sent}
                          disabled={!r.sending}
                          onChange={sent => patch(r, { sent })}
                        />
                        I sent
                      </label>
                      <label className="flex min-h-11 items-center gap-2 text-sm text-gray-800">
                        <CardCheckbox
                          label={`Card from ${r.envelope_name}`}
                          checked={r.received}
                          onChange={received => patch(r, { received })}
                        />
                        They sent
                      </label>
                    </div>
                  </article>
                </li>
              ))}
            </ul>
          </>
        )}
        {data && rows.length > 0 && visible.length === 0 && (
          <p className="px-4 py-6 text-sm text-gray-600">No households match this filter.</p>
        )}
      </section>

      {exportButton('min-h-11 w-full sm:hidden')}

      <p className="px-1 text-sm text-gray-500">
        Households sent a card in {year - 1} start the year as Sending. Marking a card sent logs no
        interaction.
      </p>

      {drawer.kind !== 'closed' && (
        <HouseholdDrawer
          householdId={drawer.kind === 'edit' ? drawer.id : null}
          currentYear={lastYear}
          onClose={() => setDrawer({ kind: 'closed' })}
          // A household added from the tab goes on the viewed year's list, and an
          // existing one found by search joins it.
          sendingYear={year}
          onPickExisting={householdId => {
            setCard.mutate({ year, householdId, patch: { sending: true } })
            setDrawer({ kind: 'closed' })
          }}
        />
      )}
      {exported && (
        <ExportDialog
          result={exported}
          onClose={() => setExported(null)}
          onShowNeedsAddress={() => {
            setFilter('needs-address')
            setExported(null)
          }}
        />
      )}
    </div>
  )
}

function Total({ label, value, of }: { label: string; value: number; of?: number }) {
  return (
    <div className="rounded-lg bg-white px-4 py-3 shadow-sm">
      <dt className="text-sm text-gray-600">{label}</dt>
      <dd className="mt-1 text-2xl font-bold text-gray-900">
        {value}
        {of !== undefined && (
          <span className="ml-1 text-sm font-normal text-gray-500">of {of}</span>
        )}
      </dd>
    </div>
  )
}

function HouseholdName({ row, onOpen }: { row: HolidayCardRowResponse; onOpen: () => void }) {
  return (
    <div>
      <button
        type="button"
        onClick={onOpen}
        className="min-h-11 text-left font-semibold text-gray-900 hover:text-blue-700 hover:underline sm:min-h-0"
      >
        {row.envelope_name}
      </button>
      {row.contacts.length > 0 && (
        <div className="text-[13px] text-gray-500 sm:mt-0.5">
          {row.contacts.map((c, i) => (
            <span key={c.contact_id}>
              {i > 0 && ', '}
              <Link
                href={`/contacts/${c.contact_id}`}
                className="inline-flex min-h-11 items-center hover:text-blue-700 hover:underline sm:inline sm:min-h-0"
              >
                {c.full_name}
              </Link>
            </span>
          ))}
        </div>
      )}
    </div>
  )
}

function AddressCell({
  row,
  oneLine,
  onAdd,
}: {
  row: HolidayCardRowResponse
  oneLine?: boolean
  onAdd: () => void
}) {
  return (
    <div className="space-y-1.5">
      {row.has_address ? (
        oneLine ? (
          <p className="text-sm text-gray-700">
            {streetLine(row.address)}, {cityLine(row.address)}
          </p>
        ) : (
          <div>
            <div className="text-gray-900">{streetLine(row.address)}</div>
            <div className="text-gray-600">{cityLine(row.address)}</div>
          </div>
        )
      ) : (
        <button
          type="button"
          onClick={onAdd}
          className="inline-flex min-h-11 items-center rounded-full bg-orange-100 px-3 text-[13px] font-semibold text-orange-800 hover:bg-orange-200 sm:min-h-0 sm:py-0.5"
        >
          Missing: add address
        </button>
      )}
      {row.stale.map(s => (
        <div key={s.contact_id}>
          <span className="inline-block rounded-full bg-amber-100 px-2.5 py-0.5 text-xs font-semibold text-amber-800">
            {staleLabel(s, row.contacts.length)}
          </span>
        </div>
      ))}
    </div>
  )
}

function SendingSwitch({
  row,
  onChange,
}: {
  row: HolidayCardRowResponse
  onChange: (next: boolean) => void
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={row.sending}
      aria-label={`Sending a card to ${row.envelope_name}`}
      onClick={() => onChange(!row.sending)}
      className="flex h-11 items-center sm:h-6"
    >
      <span
        aria-hidden="true"
        className={clsx(
          'relative inline-block h-6 w-11 rounded-full transition-colors',
          row.sending ? 'bg-blue-600' : 'bg-gray-300'
        )}
      >
        <span
          className={clsx(
            'absolute left-0 top-0.5 h-5 w-5 rounded-full bg-white shadow transition-transform',
            row.sending ? 'translate-x-[22px]' : 'translate-x-0.5'
          )}
        />
      </span>
    </button>
  )
}

function CardCheckbox({
  label,
  checked,
  disabled,
  onChange,
}: {
  label: string
  checked: boolean
  disabled?: boolean
  onChange: (next: boolean) => void
}) {
  return (
    <input
      type="checkbox"
      aria-label={label}
      checked={checked}
      disabled={disabled}
      onChange={e => onChange(e.target.checked)}
      className="h-5 w-5 accent-blue-600 disabled:opacity-40"
    />
  )
}

function totalsOf(rows: HolidayCardRowResponse[]) {
  const sending = rows.filter(r => r.sending)
  return {
    sending: sending.length,
    addressed: sending.filter(r => r.has_address).length,
    sent: rows.filter(r => r.sent).length,
    received: rows.filter(r => r.received).length,
  }
}
