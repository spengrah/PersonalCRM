import { apiClient } from './api-client'
import type {
  AdoptLocationRequest,
  ContactHouseholdResponse,
  HolidayCardExportResponse,
  HolidayCardLogReceivedRequest,
  HolidayCardLogReceivedResponse,
  HolidayCardMarkAllSentResponse,
  HolidayCardPatchRequest,
  HolidayCardStateResponse,
  HolidayCardYearResponse,
  HouseholdRequest,
  HouseholdResponse,
  HouseholdSearchResponse,
  MailingAddress,
} from '@/types/generated/contact'

export const holidayCardsApi = {
  getYear: (year: number) =>
    apiClient.get<HolidayCardYearResponse>(`/api/v1/holiday-cards/${year}`),

  setCard: (year: number, householdId: string, patch: HolidayCardPatchRequest) =>
    apiClient.put<HolidayCardStateResponse>(
      `/api/v1/holiday-cards/${year}/households/${householdId}`,
      patch
    ),

  markAllSent: (year: number) =>
    apiClient.post<HolidayCardMarkAllSentResponse>(`/api/v1/holiday-cards/${year}/mark-all-sent`),

  logReceived: (year: number, target: HolidayCardLogReceivedRequest) =>
    apiClient.post<HolidayCardLogReceivedResponse>(
      `/api/v1/holiday-cards/${year}/received`,
      target
    ),

  exportYear: (year: number) =>
    apiClient.get<HolidayCardExportResponse>(`/api/v1/holiday-cards/${year}/export`),

  search: (q: string) => apiClient.get<HouseholdSearchResponse>('/api/v1/households/search', { q }),

  getHousehold: (id: string) => apiClient.get<HouseholdResponse>(`/api/v1/households/${id}`),

  createHousehold: (input: HouseholdRequest) =>
    apiClient.post<HouseholdResponse>('/api/v1/households', input),

  updateHousehold: (id: string, input: HouseholdRequest) =>
    apiClient.put<HouseholdResponse>(`/api/v1/households/${id}`, input),

  adoptAddressCity: (householdId: string, contactId: string, location: string) =>
    apiClient.put<HouseholdResponse>(
      `/api/v1/households/${householdId}/members/${contactId}/location`,
      { location } satisfies AdoptLocationRequest
    ),

  getContactHousehold: (contactId: string) =>
    apiClient.get<ContactHouseholdResponse>(`/api/v1/contacts/${contactId}/household`),

  setContactMailingAddress: (contactId: string, address: MailingAddress) =>
    apiClient.put<ContactHouseholdResponse>(
      `/api/v1/contacts/${contactId}/mailing-address`,
      address
    ),
}
