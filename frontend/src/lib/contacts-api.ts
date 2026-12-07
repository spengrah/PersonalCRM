import { apiClient } from './api-client'
import type {
  Contact,
  CreateContactRequest,
  UpdateContactRequest,
  ContactListParams,
  OverdueContact,
} from '@/types/contact'
import type { CadenceFilter, FollowupFilter, SortField, SortOrder } from './contact-list-params'
import type {
  ContactMethodOperation,
  ContactMethodOperationsRequest,
  ContactMethodOperationsResponse,
} from '@/types/generated/contact'

export interface ContactsListResponse {
  contacts: Contact[]
  total: number
  page: number
  limit: number
  pages: number
}

export interface ContactIDsResponse {
  ids: string[]
  total: number
}

export interface ContactIDsParams {
  sort?: SortField
  order?: SortOrder
  search?: string
  cadence_filter?: CadenceFilter
  followup_filter?: FollowupFilter
}

export const contactsApi = {
  // Get all contacts
  getContacts: async (params: ContactListParams = {}): Promise<ContactsListResponse> => {
    const queryParams = {
      page: params.page || 1,
      limit: params.limit || 20,
      ...(params.search && { search: params.search }),
      ...(params.sort && { sort: params.sort }),
      ...(params.order && { order: params.order }),
      ...(params.cadence_filter && { cadence_filter: params.cadence_filter }),
      ...(params.followup_filter && { followup_filter: params.followup_filter }),
    }

    const response = await apiClient.getWithMeta<Contact[]>('/api/v1/contacts', queryParams)

    return {
      contacts: response.data || [],
      total: response.meta?.pagination?.total || 0,
      page: response.meta?.pagination?.page || 1,
      limit: response.meta?.pagination?.limit || 20,
      pages: response.meta?.pagination?.pages || 0,
    }
  },

  // Every live contact, sorted by name, fetched page by page at the largest
  // page size the API accepts (ListContactsQuery.Limit in
  // backend/internal/api/handlers/contact.go).
  getAllContacts: async (): Promise<Contact[]> => {
    const contacts: Contact[] = []
    for (let page = 1; ; page++) {
      const batch = await contactsApi.getContacts({ page, limit: 1000, sort: 'name', order: 'asc' })
      contacts.push(...batch.contacts)
      if (batch.contacts.length === 0 || contacts.length >= batch.total) return contacts
    }
  },

  // Get single contact
  getContact: async (id: string): Promise<Contact> => {
    return apiClient.get<Contact>(`/api/v1/contacts/${id}`)
  },

  // Create contact
  createContact: async (data: CreateContactRequest): Promise<Contact> => {
    return apiClient.post<Contact>('/api/v1/contacts', data)
  },

  // Update contact
  updateContact: async (id: string, data: UpdateContactRequest): Promise<Contact> => {
    return apiClient.put<Contact>(`/api/v1/contacts/${id}`, data)
  },

  // Apply contact-method operations.
  //
  // Returns the whole response, `results` included: the caller needs the
  // per-operation results to advance its acknowledged state and to learn the
  // ids the server assigned. Dropping them here would force the client to
  // re-derive server identity from the method list, which cannot be done
  // correctly — the client's normalizer and the database trigger are different
  // functions.
  applyMethodOperations: async (
    id: string,
    operations: ContactMethodOperation[]
  ): Promise<ContactMethodOperationsResponse> => {
    return apiClient.post<ContactMethodOperationsResponse>(`/api/v1/contacts/${id}/methods`, {
      operations,
    } satisfies ContactMethodOperationsRequest)
  },

  // Delete contact (soft delete)
  deleteContact: async (id: string): Promise<void> => {
    return apiClient.delete<void>(`/api/v1/contacts/${id}`)
  },

  // Skip this cycle and undo the skip.
  skipCycle: async (id: string): Promise<Contact> => {
    return apiClient.post<Contact>(`/api/v1/contacts/${id}/skip`)
  },

  undoSkip: async (id: string): Promise<Contact> => {
    return apiClient.delete<Contact>(`/api/v1/contacts/${id}/skip`)
  },

  // Get overdue contacts
  getOverdueContacts: async (): Promise<OverdueContact[]> => {
    return apiClient.get<OverdueContact[]>('/api/v1/contacts/overdue')
  },

  // Get contact IDs only (lightweight, for navigation)
  getContactIDs: async (params: ContactIDsParams = {}): Promise<ContactIDsResponse> => {
    const queryParams = {
      ids_only: 'true',
      ...(params.sort && { sort: params.sort }),
      ...(params.order && { order: params.order }),
      ...(params.search && { search: params.search }),
      ...(params.cadence_filter && { cadence_filter: params.cadence_filter }),
      ...(params.followup_filter && { followup_filter: params.followup_filter }),
    }

    return apiClient.get<ContactIDsResponse>('/api/v1/contacts', queryParams)
  },
}
