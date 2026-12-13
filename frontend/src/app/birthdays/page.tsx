import { redirect } from 'next/navigation'

// Birthdays moved into the Occasions page (OCC-002); old links land on its tab.
export default function BirthdaysRedirect() {
  redirect('/occasions?tab=birthdays')
}
