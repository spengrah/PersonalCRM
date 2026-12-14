import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { holidayCardsApi } from '@/lib/holiday-cards-api'
import { householdKeys } from '@/lib/query-keys'
import { invalidateFor } from '@/lib/query-invalidation'
import { staleTime } from '@/lib/query-client'
import type {
  HolidayCardLogReceivedRequest,
  HolidayCardPatchRequest,
  HolidayCardRowResponse,
  HolidayCardYearResponse,
  HouseholdRequest,
  MailingAddress,
} from '@/types/generated/contact'

export function useHolidayCardYear(year: number) {
  return useQuery({
    queryKey: householdKeys.year(year),
    queryFn: () => holidayCardsApi.getYear(year),
  })
}

export function useHousehold(id: string | null) {
  return useQuery({
    queryKey: householdKeys.detail(id ?? ''),
    queryFn: () => holidayCardsApi.getHousehold(id as string),
    enabled: !!id,
    // The editor starts from a fresh read every time it opens, and every time
    // it switches to another household: a cached detail is never fresh enough
    // to skip the read, which the editor waits for.
    refetchOnMount: 'always',
    staleTime: staleTime(0),
  })
}

export function useContactHousehold(contactId: string) {
  return useQuery({
    queryKey: householdKeys.forContact(contactId),
    queryFn: () => holidayCardsApi.getContactHousehold(contactId),
    enabled: !!contactId,
  })
}

export function useHouseholdSearch(q: string) {
  const trimmed = q.trim()
  return useQuery({
    queryKey: householdKeys.search(trimmed),
    queryFn: () => holidayCardsApi.search(trimmed),
    enabled: trimmed.length > 0,
  })
}

// applyCardPatch shows a change on a row before the server answers. It follows
// the server's rule (OCC-004): Sending off clears I sent, and I sent implies
// Sending. The refetch after the write replaces it with what was stored.
function applyCardPatch(
  row: HolidayCardRowResponse,
  patch: HolidayCardPatchRequest
): HolidayCardRowResponse {
  const next = { ...row, ...patch }
  if (patch.sending === false) next.sent = false
  if (patch.sent === true) next.sending = true
  return next
}

// Card mutations take the year as a variable, not from the hook's caller, so a
// retry writes to the year the user acted on even after the picker moved.
export const setHolidayCardMutationKey = ['holiday-card', 'set'] as const

export function useSetHolidayCard() {
  const queryClient = useQueryClient()
  return useMutation({
    mutationKey: setHolidayCardMutationKey,
    mutationFn: ({
      year,
      householdId,
      patch,
    }: {
      year: number
      householdId: string
      patch: HolidayCardPatchRequest
    }) => holidayCardsApi.setCard(year, householdId, patch),
    onMutate: async ({ year, householdId, patch }) => {
      const key = householdKeys.year(year)
      // A refetch landing after this change would overwrite it with older rows.
      await queryClient.cancelQueries({ queryKey: key })
      const previous = queryClient.getQueryData<HolidayCardYearResponse>(key)
      queryClient.setQueryData<HolidayCardYearResponse>(
        key,
        old =>
          old && {
            ...old,
            rows: old.rows.map(r =>
              r.household_id === householdId ? applyCardPatch(r, patch) : r
            ),
          }
      )
      return { previous }
    },
    // A refused or failed write puts the rows back as they were.
    onError: (_error, { year }, context) => {
      queryClient.setQueryData(householdKeys.year(year), context?.previous)
    },
    // The server's answer replaces the guess, so the row is right even if the
    // refetch after it fails: unmarking I sent can turn Sending off.
    onSuccess: (card, { year, householdId }) => {
      queryClient.setQueryData<HolidayCardYearResponse>(
        householdKeys.year(year),
        old =>
          old && {
            ...old,
            rows: old.rows.map(r =>
              r.household_id === householdId
                ? { ...r, sending: card.sending, sent: card.sent, received: card.received }
                : r
            ),
          }
      )
    },
    onSettled: () => invalidateFor('household:changed'),
  })
}

export function useMarkAllHolidayCardsSent() {
  return useMutation({
    mutationFn: (year: number) => holidayCardsApi.markAllSent(year),
    onSettled: () => invalidateFor('household:changed'),
  })
}

export function useLogReceivedCard() {
  return useMutation({
    mutationFn: ({ year, target }: { year: number; target: HolidayCardLogReceivedRequest }) =>
      holidayCardsApi.logReceived(year, target),
    onSettled: () => invalidateFor('household:changed'),
  })
}

export function useExportHolidayCards() {
  return useMutation({ mutationFn: (year: number) => holidayCardsApi.exportYear(year) })
}

export function useSaveHousehold() {
  return useMutation({
    mutationFn: ({ id, input }: { id: string | null; input: HouseholdRequest }) =>
      id ? holidayCardsApi.updateHousehold(id, input) : holidayCardsApi.createHousehold(input),
    // A create is not idempotent: a retry after a lost response would make a
    // second household and move the contacts into it.
    retry: false,
    onSuccess: () => invalidateFor('household:changed'),
  })
}

export function useAdoptAddressCity() {
  return useMutation({
    mutationFn: ({
      householdId,
      contactId,
      location,
    }: {
      householdId: string
      contactId: string
      location: string
    }) => holidayCardsApi.adoptAddressCity(householdId, contactId, location),
    onSuccess: (_household, { contactId }) =>
      invalidateFor('household:location-adopted', contactId),
  })
}

export function useSetContactMailingAddress(contactId: string) {
  return useMutation({
    mutationFn: (address: MailingAddress) =>
      holidayCardsApi.setContactMailingAddress(contactId, address),
    onSuccess: () => invalidateFor('household:changed'),
  })
}
