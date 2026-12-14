import type {
  HouseholdMemberResponse,
  MailingAddress,
  StaleLocationResponse,
} from '@/types/generated/contact'

export const EMPTY_ADDRESS: MailingAddress = {
  address_1: '',
  address_2: '',
  city: '',
  state: '',
  zip: '',
  country: '',
}

// The part of a Location the stale-address rule reads as its city: the part
// before the region when there are two or more ("123 Example St, Albany, NY"
// names Albany), else the only part.
export function locationCity(location: string): string {
  const parts = location.split(',').map(part => part.trim())
  return parts.length > 1 ? parts[parts.length - 2] : parts[0]
}

export function firstName(fullName: string): string {
  return fullName.trim().split(/\s+/)[0] ?? fullName
}

// The street lines of an address, joined for one line of display.
export function streetLine(a: MailingAddress): string {
  return [a.address_1, a.address_2].filter(part => part.trim() !== '').join(', ')
}

// "City, ST 12345": the second line of a mailing address.
export function cityLine(a: MailingAddress): string {
  const cityState = [a.city, a.state].filter(part => part.trim() !== '').join(', ')
  return [cityState, a.zip].filter(part => part.trim() !== '').join(' ')
}

export function memberNames(members: HouseholdMemberResponse[]): string {
  return members.map(m => m.full_name).join(', ')
}

// The stale-address warning for one member. A household of one reads as the
// mock-up's "Location is now Denver, CO"; a larger one names the member.
export function staleLabel(stale: StaleLocationResponse, memberCount: number): string {
  return memberCount > 1
    ? `${firstName(stale.full_name)}'s Location is now ${stale.location}`
    : `Location is now ${stale.location}`
}

// The envelope name the editor proposes for a set of contacts: one contact's
// full name, a shared surname ("Theo & Ana Castellanos"), or the names joined.
export function proposedEnvelopeName(names: string[]): string {
  if (names.length === 0) return ''
  if (names.length === 1) return names[0]
  const parts = names.map(n => n.trim().split(/\s+/))
  const surnames = new Set(parts.map(p => (p.length > 1 ? p[p.length - 1] : '')))
  if (surnames.size === 1 && !surnames.has('')) {
    const [surname] = surnames
    const givens = parts.map(p => p.slice(0, -1).join(' '))
    return `${givens.slice(0, -1).join(', ')} & ${givens[givens.length - 1]} ${surname}`
  }
  return `${names.slice(0, -1).join(', ')} & ${names[names.length - 1]}`
}
