'use client'

import { useId, type ReactNode } from 'react'
import { Input } from '@/components/ui/input'
import type { MailingAddress } from '@/types/generated/contact'

interface MailingAddressFieldsProps {
  value: MailingAddress
  onChange: (next: MailingAddress) => void
  children?: ReactNode
}

/** The six mailing address inputs, shared by the household editor and the contact page. */
export function MailingAddressFields({ value, onChange, children }: MailingAddressFieldsProps) {
  const id = useId()
  const field = (key: keyof MailingAddress) => ({
    id: `${id}-${key}`,
    value: value[key],
    onChange: (e: React.ChangeEvent<HTMLInputElement>) =>
      onChange({ ...value, [key]: e.target.value }),
    className: 'min-h-11 sm:min-h-0',
  })

  return (
    <fieldset className="space-y-3">
      <legend className="mb-2 text-sm font-semibold text-gray-900">Mailing address</legend>
      <Input label="Address 1" autoComplete="address-line1" {...field('address_1')} />
      <Input label="Address 2" autoComplete="address-line2" {...field('address_2')} />
      <div className="grid grid-cols-6 gap-3">
        <div className="col-span-6 sm:col-span-3">
          <Input label="City" autoComplete="address-level2" {...field('city')} />
        </div>
        <div className="col-span-3 sm:col-span-1">
          <Input label="State" autoComplete="address-level1" {...field('state')} />
        </div>
        <div className="col-span-3 sm:col-span-2">
          <Input label="Zip" autoComplete="postal-code" {...field('zip')} />
        </div>
      </div>
      <Input label="Country" autoComplete="country-name" {...field('country')} />
      {children}
    </fieldset>
  )
}
