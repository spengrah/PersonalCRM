'use client'

import { ContactSelector } from '@/components/ui/contact-selector'
import { useAllContacts } from '@/hooks/use-contacts'

interface ContactFilterProps {
  contactId: string | undefined
  onChange: (contactId: string | undefined) => void
}

/** The contact filter both tabs share: a searchable choice among all contacts. */
export function ContactFilter({ contactId, onChange }: ContactFilterProps) {
  const { data: allContacts } = useAllContacts()

  return (
    <div className="flex min-w-[16rem] flex-col gap-1 text-sm">
      <span id="contact-filter-label" className="font-medium text-gray-700">
        Contact
      </span>
      <div role="group" aria-labelledby="contact-filter-label">
        <ContactSelector
          contacts={allContacts ?? []}
          value={contactId}
          onChange={onChange}
          noContactLabel="All contacts"
        />
      </div>
    </div>
  )
}
