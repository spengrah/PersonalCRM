import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { holidayCardsApi } from '@/lib/holiday-cards-api'
import { householdKeys } from '@/lib/query-keys'
import { invalidateFor } from '@/lib/query-invalidation'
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

export function useSetHolidayCard(year: number) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: ({ householdId, patch }: { householdId: string; patch: HolidayCardPatchRequest }) =>
      holidayCardsApi.setCard(year, householdId, patch),
    onMutate: ({ householdId, patch }) => {
      queryClient.setQueryData<HolidayCardYearResponse>(
        householdKeys.year(year),
        old =>
          old && {
            ...old,
            rows: old.rows.map(r =>
              r.household_id === householdId ? applyCardPatch(r, patch) : r
            ),
          }
      )
    },
    onSettled: () => invalidateFor('household:changed'),
  })
}

export function useMarkAllHolidayCardsSent(year: number) {
  return useMutation({
    mutationFn: () => holidayCardsApi.markAllSent(year),
    onSettled: () => invalidateFor('household:changed'),
  })
}

export function useLogReceivedCard(year: number) {
  return useMutation({
    mutationFn: (target: HolidayCardLogReceivedRequest) =>
      holidayCardsApi.logReceived(year, target),
    onSettled: () => invalidateFor('household:changed'),
  })
}

export function useExportHolidayCards(year: number) {
  return useMutation({ mutationFn: () => holidayCardsApi.exportYear(year) })
}

export function useSaveHousehold() {
  return useMutation({
    mutationFn: ({ id, input }: { id: string | null; input: HouseholdRequest }) =>
      id ? holidayCardsApi.updateHousehold(id, input) : holidayCardsApi.createHousehold(input),
    onSuccess: () => invalidateFor('household:changed'),
  })
}

export function useAdoptAddressCity() {
  return useMutation({
    mutationFn: ({ householdId, contactId }: { householdId: string; contactId: string }) =>
      holidayCardsApi.adoptAddressCity(householdId, contactId),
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
